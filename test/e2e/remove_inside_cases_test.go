package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/services"
)

// theirWorktree adds a worktree of the seed repository at path, with a
// file only it holds.
func theirWorktree(t *testing.T, env *TestEnv, path string) string {
	t.Helper()
	env.RunCommand(t, env.SeedRepoPath, "git", "worktree", "add", path, "-b", "theirs")
	kept := filepath.Join(path, "precious.txt")
	WriteFile(t, kept, "p")
	return kept
}

// Moved in by hand, the repository still names the old path: that is where
// it was, not a sign of a copy.
func TestRemoveHub_RefusesWorktreeMovedInByHand(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	outside := filepath.Join(env.RootDir, "theirs")
	theirWorktree(t, env, outside)
	require.NoError(t, os.Rename(outside, filepath.Join(a, "theirs")))

	assertHubStays(t, env, a, "a worktree of ", filepath.Join(a, "theirs"))
	assert.FileExists(t, filepath.Join(a, "theirs", "precious.txt"))
}

// A filesystem that ignores case takes a hub's path in any: it is the
// same hub, with the same things inside.
func TestRemoveHub_PathInAnotherCase(t *testing.T) {
	t.Parallel()
	for name, relative := range map[string]bool{"absolute paths": false, "relative paths": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupNestedEnv(t)
			hub := cloneHub(t, env, "cased")
			typed := filepath.Join(env.RootDir, "CASED")
			if _, err := os.Stat(typed); err != nil {
				t.Skip("the filesystem tells cases apart")
			}
			if relative {
				config := filepath.Join(hub, "hop.json")
				data, err := os.ReadFile(config)
				require.NoError(t, err)
				real, err := filepath.EvalSymlinks(hub)
				require.NoError(t, err)
				text := strings.ReplaceAll(string(data), real+"/hops", "hops")
				text = strings.ReplaceAll(text, hub+"/hops", "hops")
				require.Contains(t, text, `"path": "hops/main"`)
				WriteFile(t, config, text)
			}
			kept := theirWorktree(t, env, filepath.Join(hub, "theirs"))

			for _, flag := range []string{"--dry-run", "--no-prompt"} {
				out := assertRefused(t, env, env.RootDir, []string{"remove", typed, flag}, "a worktree of ")
				assert.Equal(t, 1, strings.Count(out, "a worktree of "), out)
				assert.FileExists(t, kept)
			}

			require.NoError(t, os.RemoveAll(filepath.Dir(kept)))
			env.RunGitHop(t, env.RootDir, "remove", typed, "--no-prompt")
			assert.NoDirExists(t, hub)
		})
	}
}

// The removal deletes a worktree through a linked directory above it, so
// that is looked through too.
func TestRemoveHub_LooksThroughALinkedParentOfAWorktree(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	store := filepath.Join(env.RootDir, "store")
	require.NoError(t, os.Rename(filepath.Join(a, "hops"), store))
	require.NoError(t, os.Symlink(store, filepath.Join(a, "hops")))
	inner := filepath.Join(store, "main", "ignored", "theirs")
	kept := theirWorktree(t, env, inner)

	assertHubStays(t, env, a, "a worktree of ", "ignored/theirs")
	assert.FileExists(t, kept)

	require.NoError(t, os.RemoveAll(inner))
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")
	assert.NoDirExists(t, a)
	assert.NoDirExists(t, filepath.Join(store, "main"))
}

// A clone's linked worktrees elsewhere lose their repository with it.
func TestRemoveHub_RefusesCloneWithLinkedWorktrees(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	clone := filepath.Join(a, "plain")
	env.RunCommand(t, a, "git", "clone", plainRepo(t, env), clone)
	outside := filepath.Join(env.RootDir, "outside-wt")
	env.RunCommand(t, clone, "git", "worktree", "add", outside, "-b", "side")
	env.RunCommand(t, outside, "git", "commit", "--allow-empty", "-m", "UNPUSHED")

	assertHubStays(t, env, a, "a repository with worktrees: "+clone+"\n")
	assert.Contains(t, env.RunCommand(t, outside, "git", "log", "-1", "--format=%s"), "UNPUSHED")

	env.RunCommand(t, clone, "git", "worktree", "remove", outside)
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")
	assert.NoDirExists(t, a)
}

// A clone of a project with a hop.json of its own is a clone.
func TestRemoveHub_CloneTrackingItsOwnHopJSON(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	repo := plainRepo(t, env)
	WriteFile(t, filepath.Join(repo, "hop.json"), `{"name":"tool"}`)
	env.RunCommand(t, repo, "git", "add", "hop.json")
	env.RunCommand(t, repo, "git", "commit", "-m", "tool")
	env.RunCommand(t, a, "git", "clone", repo, filepath.Join(a, "tool"))

	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")

	assert.NoDirExists(t, a)
}

// A record of a hub long deleted says nothing about what is at its path now.
func TestRemoveHub_StaleRecordDoesNotBlock(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a")
	nested := cloneHub(t, env, "a/nested")
	require.NoError(t, os.RemoveAll(nested))
	require.NoError(t, os.MkdirAll(nested, 0o755))
	WriteFile(t, filepath.Join(nested, "notes"), "n")
	WriteFile(t, filepath.Join(nested, "hop.json"), `{"name":"tool"}`)

	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")

	assert.NoDirExists(t, a)
}

// --delete-volumes deletes the hub's volumes in a hopspace others keep, so
// they are looked through too.
func TestRemoveHub_LooksThroughDeletedVolumes(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	a := cloneHub(t, env, "a", "--global")
	cloneHub(t, env, "b", "--global")
	spaces, err := filepath.Glob(filepath.Join(env.DataHome, "*", "*", "hop.json"))
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	volumes := filepath.Join(filepath.Dir(spaces[0]), "volumes", services.HubKey(a))
	rel, err := filepath.Rel(env.RootDir, filepath.Join(volumes, "inner"))
	require.NoError(t, err)
	inner := cloneHub(t, env, rel)

	for _, flag := range []string{"--dry-run", "--no-prompt"} {
		assertRefused(t, env, env.RootDir, []string{"remove", a, "--delete-volumes", flag}, "another hub: ")
	}
	assert.DirExists(t, inner)
	env.RunGitHop(t, env.RootDir, "remove", a, "--no-prompt")
	assert.DirExists(t, inner)
}

// featureWithInside is a hub whose feature worktree holds an ignored
// worktree.
func featureWithInside(t *testing.T) (env *TestEnv, hub, wt string) {
	t.Helper()
	env = setupNestedEnv(t)
	hub = cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	wt = filepath.Join(hub, "hops", "feature")
	inner := filepath.Join(wt, "ignored", "inner")
	env.RunCommand(t, wt, "git", "worktree", "add", inner, "-b", "inner")
	// Not merged, so --merged does not remove it on its own.
	WriteFile(t, filepath.Join(inner, "new.txt"), "n")
	env.RunCommand(t, inner, "git", "add", "new.txt")
	env.RunCommand(t, inner, "git", "commit", "-m", "work")
	return env, hub, wt
}

// Nothing is run for a removal that is refused.
func TestRemoveWorktree_RefusesBeforeHooks(t *testing.T) {
	t.Parallel()
	env, hub, wt := featureWithInside(t)
	marker := filepath.Join(env.RootDir, "hook-ran")
	hook := filepath.Join(wt, ".git-hop", "hooks", "pre-worktree-remove")
	require.NoError(t, os.MkdirAll(filepath.Dir(hook), 0o755))
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755))

	for _, args := range [][]string{
		{"remove", "feature", "--no-prompt", "--force", "--no-verify"},
		{"remove", "feature", "--dry-run", "--force", "--no-verify"},
		{"remove", "--merged", "--no-prompt", "--force", "--no-verify"},
	} {
		out := assertRefused(t, env, hub, args, "a worktree of ")
		assert.NoFileExists(t, marker, "after %v", args)
		assert.NotContains(t, out, "pre-worktree-remove")
		assert.NotContains(t, out, "Removing worktree directory")
	}
}

func TestRemoveWorktree_RefusesBeforeGitflowFinish(t *testing.T) {
	t.Parallel()
	e := setupGitflowEnv(t)
	e.enable(t)
	e.gitHop(t, "add", "feature/x")
	wt := filepath.Join(e.HubPath, "hops", "feature", "x")
	WriteFile(t, filepath.Join(e.HubPath, "info", "exclude"), "ignored/\n")
	e.RunCommand(t, wt, "git", "worktree", "add", filepath.Join(wt, "ignored", "inner"), "-b", "inner")

	_, stderr := e.gitHopFails(t, "remove", "feature/x", "--no-prompt")

	assert.Contains(t, stderr, "so nothing is deleted")
	assert.Contains(t, stderr, "a worktree of ")

	for _, call := range e.flowCalls(t) {
		assert.NotContains(t, call, "finish")
	}
	assert.NoFileExists(t, filepath.Join(e.markerDir, "pre-worktree-remove"))
	assert.DirExists(t, wt)
}

func TestMerge_RefusesBeforeMerging(t *testing.T) {
	t.Parallel()
	env, hub, wt := featureWithInside(t)
	env.RunCommand(t, wt, "git", "commit", "--allow-empty", "-m", "work")
	head := func() string { return env.RunCommand(t, hub, "git", "rev-parse", "main") }
	before := head()

	assertRefused(t, env, hub, []string{"merge", "feature", "main", "--dry-run"}, "[dry-run] would refuse", "a worktree of ")
	assertRefused(t, env, hub, []string{"merge", "feature", "main"}, "a worktree of ")

	assert.Equal(t, before, head(), "main moved")
}

// A hub only the records know of is found in a worktree too.
func TestRemoveWorktree_RefusesRecordedHub(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	hub := cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	nested := cloneHub(t, env, "hub/hops/feature/ignored/nested")
	for _, gone := range []string{"hop.json", "HEAD", "worktrees", "hops"} {
		require.NoError(t, os.RemoveAll(filepath.Join(nested, gone)))
	}

	assertRefused(t, env, hub, []string{"remove", "feature", "--no-prompt", "--force", "--no-verify"},
		"state.json or the hopspace records", "ignored/nested")

	assert.DirExists(t, filepath.Join(nested, "objects"))
}
