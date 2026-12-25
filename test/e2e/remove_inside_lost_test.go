package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A worktree moved by hand is no copy because something else has turned up
// where it was.
func TestRemoveHub_RefusesMovedWorktreeWhoseOldPathIsTaken(t *testing.T) {
	t.Parallel()
	for name, take := range map[string]func(t *testing.T, env *TestEnv, old string){
		"by another repository": func(t *testing.T, env *TestEnv, old string) {
			env.RunCommand(t, env.RootDir, "git", "init", old)
		},
		"by another worktree": func(t *testing.T, env *TestEnv, old string) {
			// Elsewhere first: git still has the old path as taken.
			env.RunCommand(t, env.SeedRepoPath, "git", "worktree", "add", old+"-next", "-b", "next")
			require.NoError(t, os.Rename(old+"-next", old))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			a := cloneHub(t, env, "a")
			old := filepath.Join(env.RootDir, "oldplace")
			theirWorktree(t, env, old)
			moved := filepath.Join(a, "movedin")
			require.NoError(t, os.Rename(old, moved))
			take(t, env, old)

			assertHubStays(t, env, a, "a worktree of ", moved)
			assert.FileExists(t, filepath.Join(moved, "precious.txt"))
		})
	}
}

// submoduleWithWorktree adds a submodule to tree, committed, and a
// worktree of the submodule's repository outside, with a commit of its own.
func submoduleWithWorktree(t *testing.T, env *TestEnv, tree string) (outside string) {
	t.Helper()
	env.RunCommand(t, tree, "git", "-c", "protocol.file.allow=always", "submodule", "add", plainRepo(t, env), "sub")
	env.RunCommand(t, tree, "git", "commit", "-m", "sub")
	outside = filepath.Join(env.RootDir, "subwt")
	env.RunCommand(t, filepath.Join(tree, "sub"), "git", "worktree", "add", outside, "-b", "work")
	env.RunCommand(t, outside, "git", "commit", "--allow-empty", "-m", "UNPUSHED")
	return outside
}

// git worktree remove deletes the worktree's git directory, and with it the
// repositories of its submodules.
func TestRemoveWorktree_RefusesSubmoduleWithLinkedWorktrees(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	wt := filepath.Join(hub, "hops", "feature")
	outside := submoduleWithWorktree(t, env, wt)
	repository := env.RunCommand(t, filepath.Join(wt, "sub"), "git", "rev-parse", "--absolute-git-dir")
	repository = filepath.Clean(repository[:len(repository)-1])

	for _, args := range [][]string{
		{"remove", "feature", "--dry-run", "--force", "--no-verify"},
		{"remove", "feature", "--no-prompt", "--force", "--no-verify"},
		{"merge", "feature", "main", "--dry-run"},
		{"merge", "feature", "main"},
	} {
		assertRefused(t, env, hub, args, "a repository with worktrees: "+repository+"\n")
		assert.Contains(t, env.RunCommand(t, outside, "git", "log", "-1", "--format=%s"), "UNPUSHED", "after %v", args)
	}

	// As the hint says.
	env.RunCommand(t, repository, "git", "worktree", "remove", outside)
	env.RunGitHop(t, hub, "remove", "feature", "--no-prompt", "--force", "--no-verify")
	assert.NoDirExists(t, wt)
}

// A hub that is its repository's main working tree keeps its submodules'
// repositories in .git.
func TestRemoveHub_RefusesSubmoduleWithLinkedWorktreesInDotGit(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := filepath.Join(env.RootDir, "regular")
	env.RunCommand(t, env.RootDir, "git", "clone", env.BareRepoPath, hub)
	WriteFile(t, filepath.Join(hub, "hop.json"),
		`{"repo":{"org":"o","repo":"r","defaultBranch":"main"},"branches":{}}`)
	outside := submoduleWithWorktree(t, env, hub)

	for _, flag := range []string{"--dry-run", "--no-prompt"} {
		assertRefused(t, env, env.RootDir, []string{"remove", hub, flag}, "a repository with worktrees: ")
	}
	assert.Contains(t, env.RunCommand(t, outside, "git", "log", "-1", "--format=%s"), "UNPUSHED")
}

// A worktree whose git directory is not where it says can still be
// repaired: its repository moved, or it did, keeping relative paths.
func TestRemoveHub_RefusesWorktreeThatLostItsGitDir(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(t *testing.T, env *TestEnv, a string) (repo, wt string){
		"repository moved": func(t *testing.T, env *TestEnv, a string) (string, string) {
			wt := filepath.Join(a, "theirs")
			theirWorktree(t, env, wt)
			moved := env.SeedRepoPath + "-moved"
			require.NoError(t, os.Rename(env.SeedRepoPath, moved))
			return moved, wt
		},
		"relative worktree moved": func(t *testing.T, env *TestEnv, a string) (string, string) {
			old := filepath.Join(env.RootDir, "theirs")
			env.RunCommand(t, env.SeedRepoPath, "git", "worktree", "add", old, "-b", "theirs")
			WriteFile(t, filepath.Join(old, ".git"), "gitdir: ../seed/.git/worktrees/theirs\n")
			WriteFile(t, filepath.Join(old, "precious.txt"), "p")
			wt := filepath.Join(a, "theirs")
			require.NoError(t, os.Rename(old, wt))
			return env.SeedRepoPath, wt
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			a := cloneHub(t, env, "a")
			repo, wt := lose(t, env, a)

			assertHubStays(t, env, a, "a worktree whose git directory is missing", wt, "git worktree repair")
			assert.FileExists(t, filepath.Join(wt, "precious.txt"))

			// Repaired, it is a worktree again.
			env.RunCommand(t, repo, "git", "worktree", "repair", wt)
			assertHubStays(t, env, a, "a worktree of ", wt)
		})
	}
}

// With nothing left to repair it from, deleting the .git file says so.
func TestRemoveHub_LeftoverGitFile(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	left := filepath.Join(a, "left")
	require.NoError(t, os.MkdirAll(left, 0o755))
	WriteFile(t, filepath.Join(left, ".git"), "gitdir: "+filepath.Join(env.RootDir, "gone", "worktrees", "left")+"\n")
	// A submodule's missing repository is not a worktree's.
	sub := filepath.Join(a, "sub")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	WriteFile(t, filepath.Join(sub, ".git"), "gitdir: "+filepath.Join(env.RootDir, "gone", "modules", "sub")+"\n")

	out := assertRefused(t, env, env.RootDir, []string{"remove", a, "--no-prompt"}, left, "delete that .git file")
	assert.NotContains(t, out, sub)

	require.NoError(t, os.Remove(filepath.Join(left, ".git")))
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")
	assert.NoDirExists(t, a)
}
