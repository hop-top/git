package filelock

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, nil, 0o444))

	ok, err := Supported(path)
	require.NoError(t, err)
	assert.True(t, ok)

	_, err = Supported(path + ".missing")
	require.ErrorIs(t, err, os.ErrNotExist)

	prev := flockShared
	t.Cleanup(func() { flockShared = prev })
	flockShared = func(*os.File) (bool, error) { return false, syscall.ENOTSUP }
	if unsupported(syscall.ENOTSUP) {
		ok, err = Supported(path)
		require.NoError(t, err)
		assert.False(t, ok)
	}
}
