//go:build !windows

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A worktree that is gone has no identity to compare: its name still tells.
func TestCwdWithin_DirectoryGone(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(root, link))
	gone := filepath.Join(root, "feat")

	for cwd, want := range map[string]bool{
		gone:                                  true,
		filepath.Join(gone, "src"):            true,
		filepath.Join(link, "feat", "src"):    true,
		filepath.Join(root, "feature", "src"): false,
		root:                                  false,
	} {
		in, err := cwdWithin(cwd, gone)
		require.NoError(t, err, cwd)
		assert.Equal(t, want, in, cwd)
	}
}

// Where the file system will not say, the worktree is kept.
func TestCwdWithin_CannotBeTold(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may search any directory")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	wt := filepath.Join(root, "feat")
	require.NoError(t, os.MkdirAll(filepath.Join(locked, "sub"), 0o755))
	require.NoError(t, os.Mkdir(wt, 0o755))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	in, err := cwdWithin(filepath.Join(locked, "sub"), wt)
	assert.False(t, in)
	assert.Error(t, err)
	assert.Contains(t, keepForCwd(filepath.Join(locked, "sub"), wt, "inside"), "cannot tell")
	assert.Empty(t, keepForCwd(root, wt, "inside"))
}
