package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/testenv"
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

// lockConfig takes config.lock as another program would, and keeps it.
func lockConfig(t *testing.T, repo string) string {
	t.Helper()
	noGitWait(t)
	lock := filepath.Join(repo, ".git", "config.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	return lock
}

// lockAtTheWrite takes config.lock as git-hop is about to run `git branch`,
// after its last look for it, and holds it until git has refused a write.
func lockAtTheWrite(t *testing.T, repo string, shim testenv.GitShim) (*Git, func() int) {
	t.Helper()
	noGitWait(t)
	shim.ReleaseLock = filepath.Join(repo, ".git", "config.lock")
	refused := shim.Install(t)
	return New(WithRunner(&hookRunner{when: "branch ", before: func() { lockConfig(t, repo) }})), refused
}

// releaseOnWait holds config.lock until git-hop waits for it, and returns
// how many waits it has started.
func releaseOnWait(t *testing.T, repo string) (waits *int) {
	t.Helper()
	lock := lockConfig(t, repo)
	waits = new(int)
	old := onConfigWait
	t.Cleanup(func() { onConfigWait = old })
	onConfigWait = func() {
		*waits++
		require.NoError(t, os.Remove(lock))
	}
	return waits
}

// hookRunner runs after once a git command starting with when has run: a
// writer arriving between two of git-hop's commands. before runs ahead of
// the first such command.
type hookRunner struct {
	RealRunner
	when          string
	before, after func()
	once          sync.Once
}

func (r *hookRunner) RunInDir(dir, cmd string, args ...string) (string, error) {
	if !strings.HasPrefix(strings.Join(args, " "), r.when) {
		return r.RealRunner.RunInDir(dir, cmd, args...)
	}
	var out string
	var err error
	ran := false
	r.once.Do(func() {
		ran = true
		if r.before != nil {
			r.before()
		}
		out, err = r.RealRunner.RunInDir(dir, cmd, args...)
		if r.after != nil {
			r.after()
		}
	})
	if !ran {
		return r.RealRunner.RunInDir(dir, cmd, args...)
	}
	return out, err
}

// branchUpdates logs, through a reference-transaction hook, every change of
// what refs/heads/<branch> is at from now on: a line per creation, move and
// deletion.
func branchUpdates(t *testing.T, hub, branch string) func() string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "updates")
	hook := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = committed ]; then awk -v ref='refs/heads/%s' '$1 != $2 && $3 == ref' >>'%s'; fi\nexit 0\n", branch, log)
	require.NoError(t, os.WriteFile(filepath.Join(hub, ".git", "hooks", "reference-transaction"), []byte(hook), 0o755))
	return func() string {
		data, _ := os.ReadFile(log)
		return string(data)
	}
}

func TestCreateWorktree_ConfigLockedForAMoment(t *testing.T) {
	hub := initRepoWithRemote(t)
	path := filepath.Join(t.TempDir(), "wt")
	waits := releaseOnWait(t, hub)
	refused := testenv.GitShim{}.Install(t)

	require.NoError(t, New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, ""))
	assert.Equal(t, 1, *waits)
	assert.Zero(t, refused(), "git was not run on a locked config")

	assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "feat"))
	assert.FileExists(t, filepath.Join(path, "seed"))
}

// Another program takes the lock between git-hop's look and git's write.
func TestCreateWorktree_ConfigLockedAtTheWrite(t *testing.T) {
	hub := initRepoWithRemote(t)
	g, refused := lockAtTheWrite(t, hub, testenv.GitShim{})
	updates := branchUpdates(t, hub, "feat")

	require.NoError(t, g.CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, ""))

	assert.Equal(t, 1, refused())
	assert.Equal(t, 3, strings.Count(updates(), "\n"), "made, deleted, made: %s", updates())
	assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "feat"))
}

// A lock taken at the write and left there: the branch is made that once,
// and not again while the lock stays.
func TestCreateWorktree_ConfigLockTakenAtTheWriteStays(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	noGitWait(t)
	g := New(WithRunner(&hookRunner{when: "branch ", before: func() { lockConfig(t, hub) }}))
	updates := branchUpdates(t, hub, "feat")

	err := g.CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, "")

	require.ErrorIs(t, err, ErrConfigLocked)
	assert.Equal(t, 2, strings.Count(updates(), "\n"), "made and deleted: %s", updates())
}

// While config.lock stays, a branch whose upstream git would write is not
// made at all.
func TestCreateWorktree_NoBranchWhileConfigLocked(t *testing.T) {
	for name, tc := range map[string]struct {
		branch string
		add    func(hub, path string) error
	}{
		"from a remote branch": {"feat", func(hub, path string) error {
			return New().CreateWorktree(hub, "feat", path, "refs/remotes/origin/main", true, "")
		}},
		"tracking": {"feat", func(hub, path string) error {
			return New().CreateWorktree(hub, "feat", path, "", false, "origin/main")
		}},
		"guessed": {"theirs", func(hub, path string) error {
			return New().WorktreeAdd(hub, "theirs", path)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			shortRetry(t, 300*time.Millisecond)
			hub := initRepoWithRemote(t)
			gitOut(t, hub, "update-ref", "refs/remotes/origin/theirs", "HEAD")
			updates := branchUpdates(t, hub, tc.branch)
			lockConfig(t, hub)

			err := tc.add(hub, filepath.Join(t.TempDir(), "wt"))

			require.ErrorIs(t, err, ErrConfigLocked)
			assert.Contains(t, err.Error(), "was in the way for 300ms")
			assert.Empty(t, updates())
		})
	}
}

func TestCreateWorktree_StaleConfigLock(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	path := filepath.Join(t.TempDir(), "wt")
	lock := lockConfig(t, hub)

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
	lockConfig(t, hub)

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
	add := map[string]func(g *Git, hub, path string) error{
		"CreateWorktree": func(g *Git, hub, path string) error {
			return g.CreateWorktree(hub, "theirs", path, "", false, "")
		},
		"WorktreeAdd": func(g *Git, hub, path string) error {
			return g.WorktreeAdd(hub, "theirs", path)
		},
	}
	for name, add := range add {
		for _, remotes := range [][]string{{"origin"}, {"fork"}, {"team/a"}, {"origin", "fork"}} {
			t.Run(name+" "+strings.Join(remotes, "+"), func(t *testing.T) {
				hub := initRepoWithRemote(t)
				gitOut(t, hub, "remote", "add", "fork", gitOut(t, hub, "remote", "get-url", "origin"))
				gitOut(t, hub, "remote", "add", "team/a", gitOut(t, hub, "remote", "get-url", "origin"))
				for _, remote := range remotes {
					gitOut(t, hub, "update-ref", "refs/remotes/"+remote+"/theirs", "HEAD")
				}
				want := remotes[0]
				if len(remotes) > 1 {
					want = "origin" // not the first listed
					gitOut(t, hub, "config", "checkout.defaultRemote", want)
				}
				g, refused := lockAtTheWrite(t, hub, testenv.GitShim{})

				require.NoError(t, add(g, hub, filepath.Join(t.TempDir(), "wt")))
				assert.Equal(t, 1, refused())

				assert.Equal(t, []string{"merge refs/heads/theirs", "remote " + want},
					branchSettings(t, hub, "theirs"))
			})
		}
	}
}

func TestDeleteLocalBranch_ConfigLockedForAMoment(t *testing.T) {
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	waits := releaseOnWait(t, hub)

	require.NoError(t, New().DeleteLocalBranch(hub, "feat"))
	assert.Equal(t, 1, *waits)

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
	assert.Empty(t, branchSettings(t, hub, "feat"))
}

func TestDeleteLocalBranch_StaleConfigLock(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	lockConfig(t, hub)

	require.NoError(t, New().DeleteLocalBranch(hub, "feat"))

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

func TestRenameBranch_ConfigLocked(t *testing.T) {
	for name, early := range map[string]bool{"before the rename": true, "during the rename": false} {
		t.Run(name, func(t *testing.T) {
			hub := initRepoWithRemote(t)
			gitOut(t, hub, "branch", "feat", "origin/main")
			g := New()
			var happened func() int
			if early {
				waits := releaseOnWait(t, hub)
				happened = func() int { return *waits }
			} else {
				noGitWait(t)
				lock := filepath.Join(hub, ".git", "config.lock")
				happened = testenv.GitShim{ReleaseLock: lock}.Install(t)
				g = New(WithRunner(&hookRunner{when: "branch -m", before: func() { lockConfig(t, hub) }}))
			}

			require.NoError(t, g.RenameBranch(hub, "feat", "renamed"))

			assert.Equal(t, 1, happened())
			assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "renamed"))
			assert.Empty(t, branchSettings(t, hub, "feat"))
		})
	}
}

func TestRenameBranch_StaleConfigLockRenamesNothing(t *testing.T) {
	shortRetry(t, 300*time.Millisecond)
	hub := initRepoWithRemote(t)
	gitOut(t, hub, "branch", "feat", "origin/main")
	lockConfig(t, hub)

	err := New().RenameBranch(hub, "feat", "renamed")

	require.ErrorIs(t, err, ErrConfigLocked)
	assert.NotEmpty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

func TestWriteConfig_RetriesOnlyALockThatExists(t *testing.T) {
	shortRetry(t, 100*time.Millisecond)
	for stderr, retried := range map[string]bool{
		"error: could not lock config file config: File exists\n":       true,
		"error: could not lock config file config\nfatal: renamed\n":    true,
		"error: could not lock config file config: Permission denied\n": false,
		"fatal: a branch named 'x' already exists\n":                    false,
	} {
		hub := initRepoWithRemote(t) // a hub waited for is not waited for again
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

func TestCreateWorktree_ConfigLockedTranslated(t *testing.T) {
	hub := initRepoWithRemote(t)
	t.Setenv("LANG", "fr_FR.UTF-8")
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	g, refused := lockAtTheWrite(t, hub, testenv.GitShim{Translate: true})

	require.NoError(t, g.CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, ""))

	assert.Equal(t, 1, refused())
	assert.Equal(t, tracksOriginMain(), branchSettings(t, hub, "feat"))
}

// git has made the branch by the time it fails to write the upstream, for
// whatever reason: the branch goes, and git's error is the one reported.
func TestCreateWorktree_ConfigFailureAfterTheBranch(t *testing.T) {
	hub := initRepoWithRemote(t)
	testenv.GitShim{FailBranch: true}.Install(t)

	err := New().CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "No space left on device")
	assert.NotContains(t, err.Error(), "already exists")
	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

// commitElsewhere checks branch out in a worktree of its own and commits.
func commitElsewhere(t *testing.T, hub, branch string, add ...string) (path, commit string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "other")
	gitOut(t, hub, append([]string{"worktree", "add", "-q"}, append(add, path, branch)...)...)
	require.NoError(t, os.WriteFile(filepath.Join(path, "theirs"), []byte("x\n"), 0o644))
	gitOut(t, path, "add", "theirs")
	gitOut(t, path, "commit", "-q", "-m", "theirs")
	return path, gitOut(t, path, "rev-parse", "HEAD")
}

// Another program takes the new branch up between git's refusal and its
// deletion: nothing of theirs is undone, and the error says where it stands.
func TestCreateWorktree_BranchTakenUpBeforeItIsUndone(t *testing.T) {
	for name, tc := range map[string]struct {
		take func(t *testing.T, hub string) string
		says string
	}{
		"checked out and committed to": {func(t *testing.T, hub string) string {
			_, commit := commitElsewhere(t, hub, "feat")
			return commit
		}, "checked out at"},
		"checked out": {func(t *testing.T, hub string) string {
			path := filepath.Join(t.TempDir(), "other")
			gitOut(t, hub, "worktree", "add", "-q", path, "feat")
			return gitOut(t, path, "rev-parse", "HEAD")
		}, "checked out at"},
		"moved": {func(t *testing.T, hub string) string {
			commit := gitOut(t, hub, "commit-tree", "-p", "feat", "-m", "theirs", "feat^{tree}")
			gitOut(t, hub, "update-ref", "refs/heads/feat", commit)
			return commit
		}, "could not be deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			shortRetry(t, 300*time.Millisecond)
			hub := initRepoWithRemote(t)
			noGitWait(t)
			var commit string
			g := New(WithRunner(&hookRunner{when: "branch feat",
				before: func() { lockConfig(t, hub) },
				after:  func() { commit = tc.take(t, hub) }}))

			err := g.CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
				"refs/remotes/origin/main", true, "")

			require.ErrorIs(t, err, ErrBranchKept)
			assert.Contains(t, err.Error(), tc.says)
			assert.Contains(t, err.Error(), "could not lock config file")
			assert.Equal(t, commit, gitOut(t, hub, "rev-parse", "refs/heads/feat"))
		})
	}
}

// While git-hop waits there is no branch of its own: one made then by
// another program is that program's, as for any branch that exists.
func TestCreateWorktree_BranchCreatedDuringTheWait(t *testing.T) {
	hub := initRepoWithRemote(t)
	lockConfig(t, hub)
	var commit string
	var once sync.Once
	old := onConfigPause
	t.Cleanup(func() { onConfigPause = old })
	onConfigPause = func() {
		once.Do(func() {
			assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
			_, commit = commitElsewhere(t, hub, "main", "--no-track", "-b", "feat")
		})
	}

	err := New().CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")
	assert.Equal(t, commit, gitOut(t, hub, "rev-parse", "refs/heads/feat"))
}

func TestCreateWorktree_KilledDuringTheWait(t *testing.T) {
	const hubEnv, pausedEnv = "HOP_TEST_KILL_HUB", "HOP_TEST_KILL_PAUSED"
	if hub := os.Getenv(hubEnv); hub != "" {
		onConfigPause = func() {
			_ = os.WriteFile(os.Getenv(pausedEnv), nil, 0o644)
			time.Sleep(time.Hour)
		}
		_ = New().CreateWorktree(hub, "feat", hub+"-wt", "refs/remotes/origin/main", true, "")
		return
	}
	hub := initRepoWithRemote(t)
	lockConfig(t, hub)
	paused := filepath.Join(t.TempDir(), "paused")
	child := exec.Command(os.Args[0], "-test.run=^TestCreateWorktree_KilledDuringTheWait$")
	child.Env = append(os.Environ(), hubEnv+"="+hub, pausedEnv+"="+paused, "TMPDIR="+t.TempDir())
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Process.Kill() })

	require.Eventually(t, func() bool {
		_, err := os.Stat(paused)
		return err == nil
	}, 30*time.Second, 10*time.Millisecond)
	require.NoError(t, child.Process.Kill())
	_ = child.Wait()

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

// Killed at any point of the wait, not only in a pause: here after a few
// tries, or right after a `git branch` should one run.
func TestCreateWorktree_KilledDuringATry(t *testing.T) {
	const hubEnv, markEnv = "HOP_TEST_TRY_HUB", "HOP_TEST_TRY_MARK"
	if hub := os.Getenv(hubEnv); hub != "" {
		stop := func() {
			_ = os.WriteFile(os.Getenv(markEnv), nil, 0o644)
			time.Sleep(time.Hour)
		}
		pauses := 0
		onConfigPause = func() {
			if pauses++; pauses == 4 {
				stop()
			}
		}
		g := New(WithRunner(&hookRunner{when: "branch feat", after: stop}))
		_ = g.CreateWorktree(hub, "feat", hub+"-wt", "refs/remotes/origin/main", true, "")
		return
	}
	hub := initRepoWithRemote(t)
	lockConfig(t, hub)
	mark := filepath.Join(t.TempDir(), "mark")
	child := exec.Command(os.Args[0], "-test.run=^TestCreateWorktree_KilledDuringATry$")
	child.Env = append(os.Environ(), hubEnv+"="+hub, markEnv+"="+mark, "TMPDIR="+t.TempDir())
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Process.Kill() })

	require.Eventually(t, func() bool {
		_, err := os.Stat(mark)
		return err == nil
	}, 30*time.Second, 10*time.Millisecond)
	require.NoError(t, child.Process.Kill())
	_ = child.Wait()

	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

// staleWrite gives up on a config.lock that stays.
func staleWrite(t *testing.T, hub string) (lock string) {
	t.Helper()
	shortRetry(t, 200*time.Millisecond)
	lock = lockConfig(t, hub)
	require.ErrorIs(t, setKey(hub), ErrConfigLocked)
	return lock
}

func setKey(hub string) error {
	return WriteConfig(New().Runner, hub, func() error {
		_, err := New().Runner.RunInDir(hub, "git", "config", "hop.test", "1")
		return err
	})
}

// A lock given up on is that one file: another one, taken later by another
// program, is waited for.
func TestWriteConfig_WaitsForALaterLock(t *testing.T) {
	for name, seenGone := range map[string]bool{"seen gone": true, "not seen gone": false} {
		t.Run(name, func(t *testing.T) {
			hub := initRepoWithRemote(t)
			lock := staleWrite(t, hub)
			require.NoError(t, os.Remove(lock))
			if seenGone {
				require.NoError(t, awaitConfig(filepath.Join(hub, ".git")))
			}
			time.Sleep(20 * time.Millisecond) // so that the new lock's time differs
			waits := releaseOnWait(t, hub)

			require.NoError(t, setKey(hub))
			assert.Equal(t, 1, *waits)
		})
	}
}

// The same file still there fails at once, and says no more than is so.
func TestWriteConfig_DoesNotWaitTwiceForALock(t *testing.T) {
	hub := initRepoWithRemote(t)
	staleWrite(t, hub)
	waits := 0
	old := onConfigWait
	t.Cleanup(func() { onConfigWait = old })
	onConfigWait = func() { waits++ }

	err := setKey(hub)

	require.ErrorIs(t, err, ErrConfigLocked)
	assert.Zero(t, waits)
	assert.Contains(t, err.Error(), "config.lock was in the way for 200ms")
}

func TestWriteConfig_SuccessForgetsAGivenUpLock(t *testing.T) {
	hub := initRepoWithRemote(t)
	staleWrite(t, hub)
	require.NoError(t, WriteConfig(New().Runner, hub, func() error { return nil }))
	// The very file given up on, untouched.
	waits := 0
	old := onConfigWait
	t.Cleanup(func() { onConfigWait = old })
	onConfigWait = func() {
		waits++
		require.NoError(t, os.Remove(filepath.Join(hub, ".git", "config.lock")))
	}

	require.NoError(t, setKey(hub))
	assert.Equal(t, 1, waits)
}

// git's refusal of `git config` is read too, so it must not be translated.
func TestWriteConfig_ConfigWriteTranslated(t *testing.T) {
	hub := initRepoWithRemote(t)
	t.Setenv("LANG", "fr_FR.UTF-8")
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	lock := lockConfig(t, hub)
	refused := testenv.GitShim{ReleaseLock: lock, Translate: true}.Install(t)

	require.NoError(t, setKey(hub))
	assert.Equal(t, 1, refused())
}

// After another config failure the branch is deleted, so git's advice on
// setting its upstream is left out.
func TestCreateWorktree_ConfigNotWritable(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs a directory this user cannot write")
	}
	hub := initRepoWithRemote(t)
	locked := filepath.Join(t.TempDir(), "readonly")
	require.NoError(t, os.Mkdir(locked, 0o755))
	config := filepath.Join(hub, ".git", "config")
	require.NoError(t, os.Rename(config, filepath.Join(locked, "config")))
	require.NoError(t, os.Symlink(filepath.Join(locked, "config"), config))
	require.NoError(t, os.Chmod(locked, 0o555))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	err := New().CreateWorktree(hub, "feat", filepath.Join(t.TempDir(), "wt"),
		"refs/remotes/origin/main", true, "")

	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBranchKept)
	assert.Contains(t, err.Error(), "could not lock config file")
	assert.Contains(t, err.Error(), "Permission denied")
	assert.NotContains(t, err.Error(), "hint:")
	assert.NotContains(t, err.Error(), "set-upstream-to")
	assert.Empty(t, gitOut(t, hub, "branch", "--list", "feat"))
}

// Removing many branches must not wait out a stale lock for each.
func TestDeleteLocalBranch_WaitsForAStaleLockOnce(t *testing.T) {
	shortRetry(t, 200*time.Millisecond)
	hub := initRepoWithRemote(t)
	for _, branch := range []string{"a", "b", "c"} {
		gitOut(t, hub, "branch", branch, "main")
	}
	lockConfig(t, hub)
	waits := 0
	old := onConfigWait
	t.Cleanup(func() { onConfigWait = old })
	onConfigWait = func() { waits++ }

	for _, branch := range []string{"a", "b", "c"} {
		require.NoError(t, New().DeleteLocalBranch(hub, branch))
	}

	assert.Equal(t, 1, waits)
	assert.Equal(t, "* main", gitOut(t, hub, "branch", "--list"))
}
