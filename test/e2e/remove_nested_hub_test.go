package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupNestedEnv seeds a repository that tracks a .gitignore (ignoring
// ignored/) and a hop.json of its own.
func setupNestedEnv(t *testing.T) *TestEnv {
	t.Helper()
	env := SetupTestEnv(t)
	env.RunCommand(t, env.RootDir, "git", "init", "--bare", env.BareRepoPath)
	env.RunCommand(t, env.RootDir, "git", "clone", env.BareRepoPath, env.SeedRepoPath)
	WriteFile(t, filepath.Join(env.SeedRepoPath, ".gitignore"), "ignored/\n")
	require.NoError(t, os.MkdirAll(filepath.Join(env.SeedRepoPath, "testdata"), 0o755))
	WriteFile(t, filepath.Join(env.SeedRepoPath, "testdata", "hop.json"),
		`{"repo":{"org":"x","repo":"y"},"branches":{}}`)
	env.RunCommand(t, env.SeedRepoPath, "git", "add", ".")
	env.RunCommand(t, env.SeedRepoPath, "git", "commit", "-m", "init")
	env.RunCommand(t, env.SeedRepoPath, "git", "push", "origin", "main")
	return env
}

// cloneHub clones a hub at path, below the test's root.
func cloneHub(t *testing.T, env *TestEnv, path string, args ...string) string {
	t.Helper()
	at := filepath.Join(env.RootDir, path)
	require.NoError(t, os.MkdirAll(filepath.Dir(at), 0o755))
	env.RunGitHop(t, env.RootDir, append([]string{env.BareRepoPath, at}, args...)...)
	return at
}

// work leaves an unpushed commit and a dirty file in the main worktree of hub.
func work(t *testing.T, env *TestEnv, hub string) {
	t.Helper()
	wt := filepath.Join(hub, "hops", "main")
	env.RunCommand(t, wt, "git", "commit", "--allow-empty", "-m", "UNPUSHED")
	WriteFile(t, filepath.Join(wt, "dirty.txt"), "d")
}

func assertWork(t *testing.T, env *TestEnv, hub string) {
	t.Helper()
	wt := filepath.Join(hub, "hops", "main")
	require.FileExists(t, filepath.Join(wt, "dirty.txt"))
	assert.Contains(t, env.RunCommand(t, wt, "git", "log", "-1", "--format=%s"), "UNPUSHED")
}

// plainRepo makes a repository with no hop.json of its own.
func plainRepo(t *testing.T, env *TestEnv) string {
	t.Helper()
	repo := filepath.Join(env.RootDir, "lib")
	env.RunCommand(t, env.RootDir, "git", "init", repo)
	env.RunCommand(t, repo, "git", "commit", "--allow-empty", "-m", "lib")
	return repo
}

// assertRefused runs git-hop args, which must fail, naming each of named,
// and returns what it printed.
func assertRefused(t *testing.T, env *TestEnv, dir string, args []string, named ...string) string {
	t.Helper()
	stdout, stderr, code := env.RunCommandWithExit(t, dir, env.BinPath, args...)
	out := stdout + stderr
	assert.NotZero(t, code, out)
	for _, n := range named {
		assert.Contains(t, out, n)
	}
	return out
}

// assertHubStays checks that no form of 'remove hub' deletes anything, and
// that each names every one of named.
func assertHubStays(t *testing.T, env *TestEnv, hub string, named ...string) {
	t.Helper()
	for _, flags := range [][]string{
		{"--dry-run"},
		{"--no-prompt"},
		{"--no-prompt", "--force", "--delete-volumes", "--no-verify"},
		{"--dry-run", "--force", "--delete-volumes"},
		{}, // asked nothing: the refusal comes first
	} {
		out := assertRefused(t, env, env.RootDir, append([]string{"remove", hub}, flags...), named...)
		assert.Contains(t, out, "nothing is deleted")
	}
	assert.FileExists(t, filepath.Join(hub, "hop.json"))
	assert.DirExists(t, filepath.Join(hub, "hops", "main"))
}

func TestRemoveHub_RefusesNestedHub(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{"default": nil, "global": {"--global"}} {
		for _, recorded := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/recorded", false: "/unrecorded"}[recorded], func(t *testing.T) {
				t.Parallel()
				env := setupNestedEnv(t)
				a := cloneHub(t, env, "a", args...)
				nested := cloneHub(t, env, "a/nested", args...)
				work(t, env, nested)
				if !recorded {
					require.NoError(t, os.Remove(filepath.Join(env.StateHome, "git-hop", "state.json")))
				}

				assertHubStays(t, env, a, "another hub: "+nested)

				assertWork(t, env, nested)
				assert.FileExists(t, filepath.Join(nested, "hop.json"))
			})
		}
	}
}

// Every hub is named, however deep, inside a worktree folder or beside it.
func TestRemoveHub_NamesEveryNestedHub(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	deep := cloneHub(t, env, "a/x/y/nested")
	deeper := cloneHub(t, env, "a/x/y/nested/deeper")
	inWorktree := cloneHub(t, env, "a/hops/main/ignored/in")
	beside := cloneHub(t, env, "a/hops/beside")
	// Found by what is there.
	require.NoError(t, os.Remove(filepath.Join(env.StateHome, "git-hop", "state.json")))

	assertHubStays(t, env, a,
		"another hub: "+deep+"\n", "another hub: "+deeper+"\n",
		"another hub: "+inWorktree+"\n", "another hub: "+beside+"\n")
}

// A hub without its hop.json is still a repository with worktrees, as is
// one git hop never made.
func TestRemoveHub_RefusesNestedRepositoryWithWorktrees(t *testing.T) {
	t.Parallel()
	for name, gitDir := range map[string]string{"bare": "store", "bare .git": "store/.git"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			a := cloneHub(t, env, "a")
			repo := filepath.Join(a, gitDir)
			env.RunCommand(t, env.RootDir, "git", "clone", "--bare", env.BareRepoPath, repo)
			env.RunCommand(t, repo, "git", "worktree", "add", filepath.Join(env.RootDir, "elsewhere"), "-b", "other")

			assertHubStays(t, env, a, "a repository with worktrees: "+filepath.Join(a, "store"))
		})
	}
}

// A hub that only state knows of, its hop.json and repository gone.
func TestRemoveHub_RefusesRecordedHub(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	nested := cloneHub(t, env, "a/nested")
	for _, gone := range []string{"hop.json", "HEAD", "worktrees", "hops"} {
		require.NoError(t, os.RemoveAll(filepath.Join(nested, gone)))
	}

	for _, args := range [][]string{{"--no-prompt"}, {"--dry-run"}} {
		assertRefused(t, env, env.RootDir, append([]string{"remove", a}, args...),
			"a hub state.json or the hopspace records, with remains of one there: "+nested+"\n")
	}
	assert.DirExists(t, filepath.Join(nested, "objects"))
}

// A worktree of a repository that stays would lose its uncommitted files.
func TestRemoveHub_RefusesWorktreeOfAnotherRepository(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	theirs := filepath.Join(a, "theirs")
	env.RunCommand(t, env.SeedRepoPath, "git", "worktree", "add", theirs, "-b", "other")

	assertHubStays(t, env, a, "a worktree of ", theirs)
}

// The data-home hopspace and a worktree kept elsewhere are deleted too.
func TestRemoveHub_LooksBeyondTheHubDirectory(t *testing.T) {
	t.Parallel()
	t.Run("hopspace", func(t *testing.T) {
		t.Parallel()
		env := setupNestedEnv(t)
		a := cloneHub(t, env, "a", "--global")
		spaces, err := filepath.Glob(filepath.Join(env.DataHome, "*", "*", "hop.json"))
		require.NoError(t, err)
		require.Len(t, spaces, 1)
		rel, err := filepath.Rel(env.RootDir, filepath.Join(filepath.Dir(spaces[0]), "inner"))
		require.NoError(t, err)
		inner := cloneHub(t, env, rel)

		assertHubStays(t, env, a, "another hub: "+inner)
	})
	t.Run("worktree outside the hub", func(t *testing.T) {
		t.Parallel()
		env := setupNestedEnv(t)
		a := cloneHub(t, env, "a")
		out := filepath.Join(env.RootDir, "out")
		data, err := os.ReadFile(filepath.Join(a, "hop.json"))
		require.NoError(t, err)
		var cfg map[string]any
		require.NoError(t, json.Unmarshal(data, &cfg))
		cfg["branches"].(map[string]any)["out"] = map[string]any{"path": out, "hopspaceBranch": "out"}
		data, err = json.Marshal(cfg)
		require.NoError(t, err)
		WriteFile(t, filepath.Join(a, "hop.json"), string(data))
		inner := cloneHub(t, env, "out/inner")

		assertHubStays(t, env, a, "another hub: "+inner)
		assert.DirExists(t, inner)
	})
}

func TestRemoveHub_RefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs a directory that cannot be read")
	}
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	locked := filepath.Join(a, "hops", "main", "ignored", "locked")
	require.NoError(t, os.MkdirAll(locked, 0o755))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	assertHubStays(t, env, a, "cannot be read: "+locked)
}

// Volume data that is kept is moved, so it need not be readable.
func TestRemoveHub_UnreadableVolumeDataIsKept(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs a directory that cannot be read")
	}
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	db := filepath.Join(a, "volumes", "db")
	require.NoError(t, os.MkdirAll(db, 0o755))
	require.NoError(t, os.Chmod(db, 0))
	t.Cleanup(func() {
		_ = filepath.WalkDir(env.DataHome, func(path string, d os.DirEntry, _ error) error {
			if d != nil && d.IsDir() {
				_ = os.Chmod(path, 0o755)
			}
			return nil
		})
	})

	assertRefused(t, env, env.RootDir, []string{"remove", a, "--no-prompt", "--delete-volumes"}, "cannot be read: "+db)
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")
	assert.NoDirExists(t, a)
}

// What is not another hub goes with the hub, as before: backups, files of
// the project, submodules, a clone, a copy of a worktree, a symlink's target.
func TestRemoveHub_WhatDoesNotBlock(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	main := filepath.Join(a, "hops", "main")

	backup := filepath.Join(a, ".hop", "backups", "repair-1")
	require.NoError(t, os.MkdirAll(backup, 0o755))
	WriteFile(t, filepath.Join(backup, "hop.json"), `{"repo":{},"branches":{}}`)
	require.FileExists(t, filepath.Join(main, "testdata", "hop.json"))
	require.NoError(t, os.MkdirAll(filepath.Join(main, "ignored"), 0o755))
	WriteFile(t, filepath.Join(main, "ignored", "hop.json"), `{"name":"some other tool's"}`)
	env.RunCommand(t, main, "git", "-c", "protocol.file.allow=always", "submodule", "add", plainRepo(t, env), "sub")
	env.RunCommand(t, a, "git", "clone", filepath.Join(env.RootDir, "lib"), filepath.Join(a, "plain"))
	require.NoError(t, os.MkdirAll(filepath.Join(a, "copy"), 0o755))
	outside := cloneHub(t, env, "outside")
	work(t, env, outside)
	dotGit, err := os.ReadFile(filepath.Join(outside, "hops", "main", ".git"))
	require.NoError(t, err)
	WriteFile(t, filepath.Join(a, "copy", ".git"), string(dotGit))
	require.NoError(t, os.Symlink(outside, filepath.Join(a, "link")))
	require.NoError(t, os.Symlink(outside, filepath.Join(main, "ignored", "link")))

	env.RunGitHop(t, env.RootDir, "remove", a, "--dry-run")
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")

	assert.NoDirExists(t, a)
	assertWork(t, env, outside)
	assert.FileExists(t, filepath.Join(outside, "hop.json"))
}

// A hub's own worktrees go with it, wherever its git directory is.
func TestRemoveHub_GitDirElsewhere(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := filepath.Join(env.RootDir, "sep")
	env.RunCommand(t, env.RootDir, "git", "clone", "--separate-git-dir", filepath.Join(env.RootDir, "sep.git"), env.BareRepoPath, hub)
	env.RunCommand(t, hub, "git", "worktree", "add", filepath.Join(hub, "hops", "feature"), "-b", "feature")
	WriteFile(t, filepath.Join(hub, "hop.json"),
		`{"repo":{"org":"o","repo":"r","defaultBranch":"main"},"branches":{"feature":{"path":"hops/feature"}}}`)

	env.RunGitHop(t, env.RootDir, "remove", hub, "--no-prompt")

	assert.NoDirExists(t, hub)
}

func TestRemoveHub_AfterMovingTheNestedHubOut(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	nested := cloneHub(t, env, "a/nested")
	work(t, env, nested)
	assertRefused(t, env, env.RootDir, []string{"remove", a, "--no-prompt"}, nested)

	// As the hint says.
	moved := filepath.Join(env.RootDir, "moved")
	require.NoError(t, os.Rename(nested, moved))
	env.RunCommand(t, moved, "git", "worktree", "repair", filepath.Join(moved, "hops", "main"))
	data, err := os.ReadFile(filepath.Join(moved, "hop.json"))
	require.NoError(t, err)
	WriteFile(t, filepath.Join(moved, "hop.json"), strings.ReplaceAll(string(data), nested, moved))

	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")

	assert.NoDirExists(t, a)
	assertWork(t, env, moved)
	env.RunGitHop(t, moved, "add", "feature")
	out := env.RunGitHop(t, moved, "status")
	assert.Contains(t, out, filepath.Join(moved, "hops", "main"))
	assert.NotContains(t, out, "Missing")
}

// Only the hub's own working trees are asked what git tracks. A hub-shaped
// hop.json anywhere else blocks, though a repository there tracks it.
func TestRemoveHub_AsksNoOtherRepositoryWhatIsTracked(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	env.RunCommand(t, a, "git", "clone", env.BareRepoPath, filepath.Join(a, "plain"))

	out := assertRefused(t, env, env.RootDir, []string{"remove", a, "--no-prompt"},
		"a hop.json that reads as a hub's: "+filepath.Join(a, "plain", "testdata")+"\n")
	// It may be no more than a file: removing it as a hub is not advised.
	assert.NotContains(t, out, "git hop remove")
	assertHubStays(t, env, a, filepath.Join(a, "plain", "testdata"))
}

// git worktree remove deletes an ignored hub or worktree without a word, so
// every command that removes a worktree refuses first.
func TestRemoveWorktree_RefusesWhatLiesInside(t *testing.T) {
	t.Parallel()
	for name, put := range map[string]func(t *testing.T, env *TestEnv, wt string) (kept, named string){
		"a hub": func(t *testing.T, env *TestEnv, wt string) (string, string) {
			rel, err := filepath.Rel(env.RootDir, filepath.Join(wt, "ignored", "hub"))
			require.NoError(t, err)
			hub := cloneHub(t, env, rel)
			work(t, env, hub)
			return filepath.Join(hub, "hops", "main", "dirty.txt"), "another hub: " + hub
		},
		"a worktree of the same repository": func(t *testing.T, env *TestEnv, wt string) (string, string) {
			inner := filepath.Join(wt, "ignored", "inner")
			env.RunCommand(t, wt, "git", "worktree", "add", inner, "-b", "inner")
			// Not merged, so --merged does not remove it on its own.
			WriteFile(t, filepath.Join(inner, "new.txt"), "n")
			env.RunCommand(t, inner, "git", "add", "new.txt")
			env.RunCommand(t, inner, "git", "commit", "-m", "work")
			WriteFile(t, filepath.Join(inner, "dirty.txt"), "d")
			return filepath.Join(inner, "dirty.txt"), ": " + inner
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			hub := cloneHub(t, env, "hub")
			env.RunGitHop(t, hub, "add", "feature")
			// As git names it, which the refusal does.
			wt, err := filepath.EvalSymlinks(filepath.Join(hub, "hops", "feature"))
			require.NoError(t, err)
			root, err := filepath.EvalSymlinks(env.RootDir)
			require.NoError(t, err)
			env.RootDir = root
			kept, named := put(t, env, wt)

			for _, args := range [][]string{
				{"remove", "feature", "--no-prompt", "--force", "--no-verify"},
				{"remove", "feature", "--dry-run", "--force", "--no-verify"},
				{"remove", "--merged", "--no-prompt", "--force", "--no-verify"},
				{"remove", "--merged", "--dry-run"},
				{"merge", "feature", "main", "--dry-run"},
				{"merge", "feature", "main"},
			} {
				assertRefused(t, env, hub, args, named)
				assert.FileExists(t, kept, "after %v", args)
			}
			assert.Contains(t, env.RunCommand(t, hub, "git", "branch", "--list", "feature"), "feature")
		})
	}
}

// A submodule and a file of the project named hop.json go with a worktree.
func TestRemoveWorktree_WhatDoesNotBlock(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	wt := filepath.Join(hub, "hops", "feature")
	env.RunCommand(t, wt, "git", "-c", "protocol.file.allow=always", "submodule", "add", plainRepo(t, env), "sub")

	env.RunGitHop(t, hub, "remove", "feature", "--no-prompt", "--force", "--no-verify")

	assert.NoDirExists(t, wt)
}
