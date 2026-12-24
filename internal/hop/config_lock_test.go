package hop_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/testenv"
)

// lockedRepo is a repository with an origin URL whose config.lock another
// program holds for a moment from now.
func lockedRepo(t *testing.T) (string, func(...string) string) {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("init", "-q", "--initial-branch=main")
	run("commit", "-q", "--allow-empty", "-m", "one")
	run("remote", "add", "origin", repo)
	run("branch", "old")
	run("commit", "-q", "--allow-empty", "-m", "two")
	run("update-ref", "refs/remotes/origin/old", "HEAD")
	return repo, run
}

// lockConfig takes config.lock as another program would.
func lockConfig(t *testing.T, repo string) string {
	t.Helper()
	// Newer git waits for config.lock itself, which would hide the retry.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.configLockTimeout")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	lock := filepath.Join(repo, ".git", "config.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	return lock
}

// lockForOneRefusal holds config.lock until git has refused a write.
func lockForOneRefusal(t *testing.T, repo string) (refused func() int) {
	t.Helper()
	lock := lockConfig(t, repo)
	return testenv.GitShim{ReleaseLock: lock}.Install(t)
}

// afterRefusal runs then once, after the first git command git refused for
// the config: what another program does while git-hop waits.
type afterRefusal struct {
	git.RealRunner
	then func()
}

func (r *afterRefusal) RunInDir(dir, cmd string, args ...string) (string, error) {
	out, err := r.RealRunner.RunInDir(dir, cmd, args...)
	if err != nil && r.then != nil && strings.Contains(err.Error(), "could not lock config file") {
		then := r.then
		r.then = nil
		then()
	}
	return out, err
}

// The fast-forward is checked again for each try: commits the branch gained
// while git-hop waited are not dropped.
func TestCreateWorktree_FastForwardKeepsCommitsMadeDuringTheWait(t *testing.T) {
	for name, gain := range map[string]func(t *testing.T, repo string, run func(...string) string) string{
		"checked out and committed to": func(t *testing.T, repo string, run func(...string) string) string {
			other := filepath.Join(t.TempDir(), "other")
			run("worktree", "add", "-q", other, "old")
			run("-C", other, "commit", "-q", "--allow-empty", "-m", "theirs")
			return run("-C", other, "rev-parse", "HEAD")
		},
		"moved": func(t *testing.T, repo string, run func(...string) string) string {
			commit := run("commit-tree", "-p", "old", "-m", "theirs", "old^{tree}")
			run("update-ref", "refs/heads/old", commit)
			return commit
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, run := lockedRepo(t)
			lock := lockConfig(t, repo)
			var theirs string
			runner := &afterRefusal{then: func() {
				theirs = gain(t, repo, run)
				require.NoError(t, os.Remove(lock))
			}}
			wm := hop.NewWorktreeManager(afero.NewOsFs(), git.New(git.WithRunner(runner)))
			wm.EnforceStartPoint = true

			_, err := wm.CreateWorktree(nil, repo, "old", filepath.Join(t.TempDir(), "wt"),
				"o", "r", "main", "refs/remotes/origin/old")

			require.Error(t, err)
			assert.Equal(t, theirs, run("rev-parse", "refs/heads/old"))
		})
	}
}

// --from fast-forwards an existing branch with 'git branch -f', which writes
// its upstream.
func TestCreateWorktree_FastForwardWithConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	wm := hop.NewWorktreeManager(afero.NewOsFs(), git.New())
	wm.EnforceStartPoint = true
	refused := lockForOneRefusal(t, repo)

	hubWorktree := filepath.Join(t.TempDir(), "wt")
	_, err := wm.CreateWorktree(nil, repo, "old", hubWorktree, "o", "r", "main", "refs/remotes/origin/old")

	require.NoError(t, err)
	assert.Equal(t, 1, refused())
	assert.Equal(t, "origin", run("config", "--get", "branch.old.remote"))
}

func TestRestoreOriginFetchRefspec_ConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	run("config", "--unset-all", "remote.origin.fetch")
	refused := lockForOneRefusal(t, repo)

	restored, err := hop.RestoreOriginFetchRefspec(git.New(), repo)

	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, 1, refused())
	assert.Equal(t, hop.OriginFetchRefspec, run("config", "--get", "remote.origin.fetch"))
}

func TestApplier_RestoreFetchRefspec_ConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	run("config", "--unset-all", "remote.origin.fetch")
	refused := lockForOneRefusal(t, repo)

	n, err := hop.NewApplier(afero.NewOsFs(), git.New()).Apply(&hop.Plan{Actions: []hop.Action{
		{Kind: hop.ActionRestoreFetchRefspec, WorktreePath: repo, NewValue: hop.OriginFetchRefspec},
	}})

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, refused())
	assert.Equal(t, hop.OriginFetchRefspec, run("config", "--get", "remote.origin.fetch"))
}
