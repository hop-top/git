package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/git"
	"hop.top/git/internal/testenv"
)

// move rewrites git-flow's settings while adds may be writing the config.
func TestGitflowMoveConfig_ConfigLocked(t *testing.T) {
	repo := t.TempDir()
	run := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return string(out)
	}
	run("init", "-q")
	run("config", "gitflow.branch.feat.base", "main")
	// Newer git waits for config.lock itself, which would hide the retry.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.configLockTimeout")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	lock := filepath.Join(repo, ".git", "config.lock")
	refused := testenv.GitShim{ReleaseLock: lock}.Install(t)
	lockAgain := func() { require.NoError(t, os.WriteFile(lock, nil, 0o644)) }

	lockAgain()
	moved, err := rekeyGitflowBranchConfig(git.New(), repo, "feat", "renamed")
	require.NoError(t, err)
	assert.True(t, moved)
	assert.Equal(t, 1, refused())

	lockAgain()
	n, err := rebaseGitflowBranchConfig(git.New(), repo, "main", "trunk")
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 2, refused())
	assert.Equal(t, "trunk\n", run("config", "gitflow.branch.renamed.base"))
}
