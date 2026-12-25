package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Removing a clone removes a link in its .git, not what the link leads to,
// so that is not looked through.
func TestRemoveHub_DoesNotFollowLinksInDotGit(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"modules", "worktrees"} {
		t.Run(held, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			a := cloneHub(t, env, "a")
			outside := filepath.Join(env.RootDir, "outside")
			require.NoError(t, os.MkdirAll(filepath.Join(outside, "proj"), 0o755))
			config := filepath.Join(outside, "proj", "hop.json")
			WriteFile(t, config, `{"repo":{"org":"x","repo":"y"},"branches":{}}`)
			clone := filepath.Join(a, "clone")
			env.RunCommand(t, a, "git", "init", clone)
			require.NoError(t, os.RemoveAll(filepath.Join(clone, ".git", held)))
			require.NoError(t, os.Symlink(outside, filepath.Join(clone, ".git", held)))

			env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")

			assert.NoDirExists(t, a)
			assert.FileExists(t, config)
		})
	}
}

// Worktrees git keeps a record of through a link are worktrees all the same.
func TestRemoveHub_RefusesCloneWithLinkedWorktreeRecords(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	clone := filepath.Join(a, "plain")
	env.RunCommand(t, a, "git", "clone", plainRepo(t, env), clone)
	env.RunCommand(t, clone, "git", "worktree", "add", filepath.Join(env.RootDir, "outside-wt"), "-b", "side")
	records := filepath.Join(env.RootDir, "records")
	require.NoError(t, os.Rename(filepath.Join(clone, ".git", "worktrees"), records))
	require.NoError(t, os.Symlink(records, filepath.Join(clone, ".git", "worktrees")))

	assertHubStays(t, env, a, "a repository with worktrees: "+clone+"\n")
}

// A copy of a worktree since removed cannot be repaired, though its
// repository is there: the hint covers it.
func TestRemoveHub_CopyOfARemovedWorktree(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	copied := filepath.Join(hub, "feature.bak")
	env.RunCommand(t, hub, "cp", "-R", filepath.Join("hops", "feature"), copied)
	env.RunGitHop(t, hub, "remove", "feature", "--no-prompt", "--force", "--no-verify")

	assertRefused(t, env, env.RootDir, []string{"remove", hub, "--no-prompt"}, copied,
		"cannot be repaired", "record of this worktree", "delete that .git file")
	_, _, code := env.RunCommandWithExit(t, hub, "git", "worktree", "repair", copied)
	assert.NotZero(t, code, "the copy was repaired")

	require.NoError(t, os.Remove(filepath.Join(copied, ".git")))
	// No longer in a worktree, the project's own hop.json fixture reads as
	// a hub's, and is named with its own way out.
	fixture := filepath.Join(copied, "testdata")
	assertRefused(t, env, env.RootDir, []string{"remove", hub, "--no-prompt"}, "a hop.json that reads as a hub's: ", "delete the file")
	require.NoError(t, os.RemoveAll(fixture))
	env.RunGitHop(t, env.RootDir, "remove", hub, "--no-prompt")
	assert.NoDirExists(t, hub)
}
