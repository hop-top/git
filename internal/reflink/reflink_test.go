package reflink_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/reflink"
)

// Cargo compares modification times, so a clone must keep them.
func TestFile_KeepsContentModeAndMtime(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("artifact"), 0o755))
	require.NoError(t, os.Chmod(src, 0o755))
	built := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(src, built, built))

	err := reflink.File(src, dst)
	if errors.Is(err, reflink.ErrUnsupported) {
		assert.NoFileExists(t, dst, "no half-made file where the filesystem cannot clone")
		t.Skipf("filesystem cannot clone: %v", err)
	}
	require.NoError(t, err)

	data, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "artifact", string(data))
	info, err := os.Stat(dst)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	assert.True(t, info.ModTime().Equal(built), "mtime %s, want %s", info.ModTime(), built)

	// A clone is its own file: writing it leaves the source alone.
	require.NoError(t, os.WriteFile(dst, []byte("rebuilt"), 0o755))
	data, err = os.ReadFile(src)
	require.NoError(t, err)
	assert.Equal(t, "artifact", string(data))
}

func TestFile_NeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("new"), 0o644))
	require.NoError(t, os.WriteFile(dst, []byte("old"), 0o644))

	require.Error(t, reflink.File(src, dst))

	data, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "old", string(data))
}
