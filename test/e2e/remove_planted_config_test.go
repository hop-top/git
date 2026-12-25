package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantGitDir makes dir a git dir whose config has git run a command that
// writes marker, with tree as its working tree.
func plantGitDir(t *testing.T, dir, tree, marker string) {
	t.Helper()
	for _, d := range []string{"objects", "refs"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	script := marker + ".sh"
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755))
	WriteFile(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
	WriteFile(t, filepath.Join(dir, "config"),
		"[core]\n\trepositoryformatversion = 0\n\tbare = false\n\tworktree = "+tree+"\n\tfsmonitor = "+script+"\n")
}

// What lies in a removed tree is never a repository git is run in: its
// config could run any command, from a remove or its dry run.
func TestRemove_RunsNothingFromPlantedConfig(t *testing.T) {
	t.Parallel()
	plants := map[string]func(t *testing.T, env *TestEnv, at, marker string){
		// Looks like a bare repository.
		"bare layout": func(t *testing.T, _ *TestEnv, at, marker string) {
			plantGitDir(t, at, at, marker)
		},
		// A hop.json beside a .git file naming a git dir elsewhere.
		"git file": func(t *testing.T, env *TestEnv, at, marker string) {
			gitDir := filepath.Join(env.RootDir, "planted.git")
			plantGitDir(t, gitDir, at, marker)
			require.NoError(t, os.MkdirAll(at, 0o755))
			WriteFile(t, filepath.Join(at, ".git"), "gitdir: "+gitDir+"\n")
			WriteFile(t, filepath.Join(at, "hop.json"), "{}")
		},
	}
	for name, plant := range plants {
		for what, branch := range map[string]string{"hub": "", "worktree": "feature"} {
			t.Run(what+"/"+name, func(t *testing.T) {
				t.Parallel()
				env := setupNestedEnv(t)
				hub := cloneHub(t, env, "hub")
				env.RunGitHop(t, hub, "add", "feature")
				wt := filepath.Join(hub, "hops", "feature")
				marker := filepath.Join(env.RootDir, "ran")
				plant(t, env, filepath.Join(wt, "ignored", "planted"), marker)

				target := []string{"remove", hub}
				if branch != "" {
					target = []string{"remove", branch}
				}
				for _, flag := range []string{"--dry-run", "--no-prompt"} {
					env.RunGitHop(t, hub, append(target, flag, "--force", "--no-verify")...)
					assert.NoFileExists(t, marker, "%s ran the planted command", flag)
				}
				assert.NoDirExists(t, wt)
			})
		}
	}
}

// A bare layout the project tracks is a file of the project, not a
// repository to keep.
func TestRemove_TrackedBareLayoutDoesNotBlock(t *testing.T) {
	t.Parallel()
	env := setupNestedEnv(t)
	for _, name := range []string{"HEAD", "objects/.keep", "refs/.keep", "worktrees/x/gitdir"} {
		path := filepath.Join(env.SeedRepoPath, "testdata", "repo.git", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		WriteFile(t, path, "x\n")
	}
	env.RunCommand(t, env.SeedRepoPath, "git", "add", "testdata")
	env.RunCommand(t, env.SeedRepoPath, "git", "commit", "-m", "fixture")
	env.RunCommand(t, env.SeedRepoPath, "git", "push", "origin", "main")
	hub := cloneHub(t, env, "hub")
	env.RunGitHop(t, hub, "add", "feature")
	require.FileExists(t, filepath.Join(hub, "hops", "feature", "testdata", "repo.git", "HEAD"))

	env.RunGitHop(t, hub, "remove", "feature", "--no-prompt", "--force", "--no-verify")
	env.RunGitHop(t, env.RootDir, "remove", hub, "--no-prompt")

	assert.NoDirExists(t, hub)
}
