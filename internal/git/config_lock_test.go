package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
)

// gitOut runs real git in dir and returns its trimmed output.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// branchSettings is what the config holds for branch, its name left out.
func branchSettings(t *testing.T, dir, branch string) []string {
	t.Helper()
	cmd := exec.Command("git", "config", "--get-regexp", `^branch\.`+branch+`\.`)
	cmd.Dir = dir
	out, _ := cmd.Output()
	var settings []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			settings = append(settings, strings.TrimPrefix(line, "branch."+branch+"."))
		}
	}
	slices.Sort(settings)
	return settings
}

func tracksOriginMain() []string { return []string{"merge refs/heads/main", "remote origin"} }

func shortRetry(t *testing.T, d time.Duration) {
	t.Helper()
	old := configRetry
	configRetry = d
	t.Cleanup(func() { configRetry = old })
}

// noGitWait stops git, 2.55 or so and later, from waiting for config.lock
// itself, which would hide what is tested here.
func noGitWait(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.configLockTimeout")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
}

// lockConfig takes config.lock as another program would, for d; 0 keeps it.
func lockConfig(t *testing.T, repo string, d time.Duration) string {
	t.Helper()
	noGitWait(t)
	lock := filepath.Join(repo, ".git", "config.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	if d > 0 {
		timer := time.AfterFunc(d, func() { _ = os.Remove(lock) })
		t.Cleanup(func() { timer.Stop() })
	}
	return lock
}

// lockingRunner takes config.lock for a moment right before the first git
// command that starts with before: a writer arriving between two of
// git-hop's commands.
type lockingRunner struct {
	RealRunner
	t      *testing.T
	repo   string
	before string
	once   sync.Once
}

func (r *lockingRunner) RunInDir(dir, cmd string, args ...string) (string, error) {
	if strings.HasPrefix(strings.Join(args, " "), r.before) {
		r.once.Do(func() { lockConfig(r.t, r.repo, 500*time.Millisecond) })
	}
	return r.RealRunner.RunInDir(dir, cmd, args...)
}

func TestCreateWorktree_ConfigLockedForAMoment(t *testing.T) {
	hub := initRepoWithRemote(t)
	path := filepath.Join(t.TempDir(), "wt")
	lockConfig(t, hub, time.Second)

	require.NoError(t, New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, ""))

	assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "feat"))
	assert.FileExists(t, filepath.Join(path, "seed"))
}

func TestCreateWorktree_StaleConfigLock(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	path := filepath.Join(t.TempDir(), "wt")
	lock := lockConfig(t, hub, 0)

	err := New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, "")

	require.ErrorIs(t, err, ErrConfigLocked)
	real, evalErr := filepath.EvalSymlinks(lock)
	require.NoError(t, evalErr)
	assert.Contains(t, err.Error(), "config.lock")
	assert.True(t, strings.Contains(err.Error(), lock) || strings.Contains(err.Error(), real),
		"the error must name the file: %v", err)
	assert.FileExists(t, lock, "git-hop must not delete another's lock")
	assert.NoDirExists(t, path)
	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"),
		"a branch without its upstream would be taken as it is next time")

	require.NoError(t, os.Remove(lock))
	require.NoError(t, New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, ""))
	assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "feat"))
}

// A branch that tracks nothing writes no config, so no lock stops it.
func TestCreateWorktree_StaleConfigLockNothingToWrite(t *testing.T) {
	hub := initRepoWithRemote(t)
	lockConfig(t, hub, 0)

	require.NoError(t, New().CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"), "main", true, ""))
}

func TestCreateWorktree_TakesTurnsOnTheHubLock(t *testing.T) {
	hub := initRepoWithRemote(t)
	held := filelock.New(filepath.Join(hub, ".git", ConfigLockName))
	ok, err := held.TryAcquire()
	require.NoError(t, err)
	require.True(t, ok)

	done := make(chan error, 1)
	path := filepath.Join(t.TempDir(), "wt")
	go func() {
		done <- New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, "")
	}()
	select {
	case err := <-done:
		t.Fatalf("wrote the config while another run held the lock (err %v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))

	require.NoError(t, held.Release())
	require.NoError(t, <-done)
}

// post-checkout may run git-hop, which would wait for the lock.
func TestCreateWorktree_HubLockFreeDuringCheckout(t *testing.T) {
	hub := initRepoWithRemote(t)
	seen := filepath.Join(t.TempDir(), "seen")
	hook := fmt.Sprintf("#!/bin/sh\nif [ -e '%s' ]; then echo held; else echo free; fi >'%s'\n",
		filepath.Join(hub, ".git", ConfigLockName), seen)
	require.NoError(t, os.WriteFile(filepath.Join(hub, ".git", "hooks", "post-checkout"), []byte(hook), 0o755))

	require.NoError(t, New().CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, ""))

	got, err := os.ReadFile(seen)
	require.NoError(t, err)
	assert.Equal(t, "free\n", string(got))
}

func TestCreateWorktree_Parallel(t *testing.T) {
	hub := initRepoWithRemote(t)
	root := t.TempDir()
	const n = 20
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("p%d", i)
			errs[i] = New().CreateWorktree(hub, name, filepath.Join(root, name),
				"refs/remotes/origin/main", true, "")
		}()
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, fmt.Sprintf("p%d", i)))
	}
}

// The branch is made by 'git branch' before the worktree; its settings must
// be those 'git worktree add -b' gives, whatever the user configured.
func TestCreateWorktree_SettingsMatchGit(t *testing.T) {
	configs := [][]string{
		nil,
		{"branch.autoSetupMerge", "false"},
		{"branch.autoSetupMerge", "always"},
		{"branch.autoSetupMerge", "inherit"},
		{"branch.autoSetupMerge", "simple"},
		{"branch.autoSetupRebase", "always"},
		{"branch.autoSetupRebase", "remote"},
		{"branch.autoSetupRebase", "local"},
		{"push.autoSetupRemote", "true"},
	}
	starts := []string{"refs/remotes/origin/main", "origin/main", "refs/heads/main", "main", ""}
	for _, cfg := range configs {
		t.Run(strings.Join(cfg, "="), func(t *testing.T) {
			hub := initRepoWithRemote(t)
			if cfg != nil {
				gitOut(t, hub, "config", cfg[0], cfg[1])
			}
			root := t.TempDir()
			for i, start := range starts {
				plain, ours := fmt.Sprintf("plain%d", i), fmt.Sprintf("ours%d", i)
				args := []string{"worktree", "add", "-b", plain, filepath.Join(root, plain)}
				if start != "" {
					args = append(args, start)
				}
				gitOut(t, hub, args...)
				require.NoError(t, New().CreateWorktree(hub, ours, filepath.Join(root, ours), start, true, ""))

				assert.Equal(t, branchSettings(t, hub, plain), branchSettings(t, hub, ours), "start %q", start)
				assert.Equal(t, gitOut(t, hub, "rev-parse", plain), gitOut(t, hub, "rev-parse", ours))
			}
		})
	}
}

// 'git worktree add <path> <branch>' creates a branch a remote has, and
// writes its upstream: that write takes its turn too.
func TestWorktreeAdd_GuessedRemoteBranch(t *testing.T) {
	add := map[string]func(hub, path string) error{
		"CreateWorktree": func(hub, path string) error {
			return New().CreateWorktree(hub, "theirs", path, "", false, "")
		},
		"WorktreeAdd": func(hub, path string) error {
			return New().WorktreeAdd(hub, "theirs", path)
		},
	}
	for name, add := range add {
		for _, remotes := range [][]string{{"origin"}, {"fork"}, {"origin", "fork"}} {
			t.Run(name+" "+strings.Join(remotes, "+"), func(t *testing.T) {
				hub := initRepoWithRemote(t)
				gitOut(t, hub, "remote", "add", "fork", gitOut(t, hub, "remote", "get-url", "origin"))
				for _, remote := range remotes {
					gitOut(t, hub, "update-ref", "refs/remotes/"+remote+"/theirs", "HEAD")
				}
				want := remotes[0]
				if len(remotes) > 1 {
					want = "origin" // not the first listed
					gitOut(t, hub, "config", "checkout.defaultRemote", want)
				}
				lockConfig(t, hub, time.Second)

				require.NoError(t, add(hub, filepath.Join(t.TempDir(), "wt")))

				assert.Equal(t, []string{"merge refs/heads/theirs", "remote " + want},
					branchSettings(t, hub, "theirs"))
			})
		}
	}
}

func TestDeleteLocalBranch_ConfigLockedForAMoment(t *testing.T) {
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	lockConfig(t, hub, 500*time.Millisecond)

	require.NoError(t, New().DeleteLocalBranch(hub, "feat"))

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
	assert.Empty(t, branchSettings(t, hub, "feat"))
}

func TestDeleteLocalBranch_StaleConfigLock(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	lockConfig(t, hub, 0)

	require.NoError(t, New().DeleteLocalBranch(hub, "feat"))

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

func TestRenameBranch_ConfigLocked(t *testing.T) {
	for name, early := range map[string]bool{"before the rename": true, "during the rename": false} {
		t.Run(name, func(t *testing.T) {
			hub := initRepoWithRemote(t)
			gitOut(t, hub, "branch", "feat", "origin/main")
			g := New()
			if early {
				lockConfig(t, hub, 500*time.Millisecond)
			} else {
				g = New(WithRunner(&lockingRunner{t: t, repo: hub, before: "branch -m"}))
			}

			require.NoError(t, g.RenameBranch(hub, "feat", "renamed"))

			assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "renamed"))
			assert.Empty(t, branchSettings(t, hub, "feat"))
		})
	}
}

func TestRenameBranch_StaleConfigLockRenamesNothing(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	lockConfig(t, hub, 0)

	err := New().RenameBranch(hub, "feat", "renamed")

	require.ErrorIs(t, err, ErrConfigLocked)
	assert.NotEmpty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

func TestWriteConfig_RetriesOnlyALockThatExists(t *testing.T) {
	shortRetry(t, 100*time.Millisecond)
	hub := initRepoWithRemote(t)
	for stderr, retried := range map[string]bool{
		"error: could not lock config file config: File exists\n":       true,
		"error: could not lock config file config\nfatal: renamed\n":    true,
		"error: could not lock config file config: Permission denied\n": false,
		"fatal: a branch named 'x' already exists\n":                    false,
	} {
		calls := 0
		err := WriteConfig(New().Runner, hub, func() error {
			calls++
			return errors.New(stderr)
		})
		require.Error(t, err)
		assert.Equal(t, retried, calls > 1, "%q: %d calls", stderr, calls)
		assert.Equal(t, retried, errors.Is(err, ErrConfigLocked), "%q", stderr)
	}
}
