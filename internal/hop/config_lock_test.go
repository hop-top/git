package hop_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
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

func lockForAMoment(t *testing.T, repo string) {
	t.Helper()
	// Newer git waits for config.lock itself, which would hide the retry.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.configLockTimeout")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	lock := filepath.Join(repo, ".git", "config.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	timer := time.AfterFunc(500*time.Millisecond, func() { _ = os.Remove(lock) })
	t.Cleanup(func() { timer.Stop() })
}

// --from fast-forwards an existing branch with 'git branch -f', which writes
// its upstream.
func TestCreateWorktree_FastForwardWithConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	wm := hop.NewWorktreeManager(afero.NewOsFs(), git.New())
	wm.EnforceStartPoint = true
	lockForAMoment(t, repo)

	hubWorktree := filepath.Join(t.TempDir(), "wt")
	_, err := wm.CreateWorktree(nil, repo, "old", hubWorktree, "o", "r", "main", "refs/remotes/origin/old")

	require.NoError(t, err)
	assert.Equal(t, "origin", run("config", "--get", "branch.old.remote"))
}

func TestRestoreOriginFetchRefspec_ConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	run("config", "--unset-all", "remote.origin.fetch")
	lockForAMoment(t, repo)

	restored, err := hop.RestoreOriginFetchRefspec(git.New(), repo)

	require.NoError(t, err)
	assert.True(t, restored)
	assert.Equal(t, hop.OriginFetchRefspec, run("config", "--get", "remote.origin.fetch"))
}

func TestApplier_RestoreFetchRefspec_ConfigLocked(t *testing.T) {
	repo, run := lockedRepo(t)
	run("config", "--unset-all", "remote.origin.fetch")
	lockForAMoment(t, repo)

	n, err := hop.NewApplier(afero.NewOsFs(), git.New()).Apply(&hop.Plan{Actions: []hop.Action{
		{Kind: hop.ActionRestoreFetchRefspec, WorktreePath: repo, NewValue: hop.OriginFetchRefspec},
	}})

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, hop.OriginFetchRefspec, run("config", "--get", "remote.origin.fetch"))
}
