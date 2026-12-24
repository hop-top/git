package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/testenv"
)

// doctor --fix writes the hub's config while adds may be writing it.
func TestHubScope_WritesWithConfigLocked(t *testing.T) {
	dir := newHubRepo(t)
	setLocal(t, dir, map[string]string{"hop.unusedThresholdDays": "1"})
	// Newer git waits for config.lock itself, which would hide the retry; the
	// scope takes its environment as it is made.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.configLockTimeout")
	t.Setenv("GIT_CONFIG_VALUE_0", "0")
	lock := filepath.Join(dir, "config.lock")
	// Translated, as git may be: the scope asks git for its own words.
	refused := testenv.GitShim{ReleaseLock: lock, Translate: true}.Install(t)
	s := hubScope(t, dir)
	lockAgain := func() { require.NoError(t, os.WriteFile(lock, nil, 0o644)) }

	lockAgain()
	require.NoError(t, s.RemoveStaleRetiredSetting("hop.unusedThresholdDays"))
	_, set := gitIn(t, dir, "config", "--local", "--get", "hop.unusedThresholdDays")
	assert.False(t, set)
	assert.Equal(t, 1, refused())

	lockAgain()
	require.NoError(t, s.SetRepositoryFormatVersion1())
	version, _ := gitIn(t, dir, "config", "--local", "--get", "core.repositoryformatversion")
	assert.Equal(t, "1\n", version)
	assert.Equal(t, 2, refused())
}
