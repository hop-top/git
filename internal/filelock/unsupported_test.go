//go:build !windows

package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func failingFlock(t *testing.T, err error) {
	t.Helper()
	prev := flock
	flock = func(*os.File) (bool, error) { return false, err }
	t.Cleanup(func() { flock = prev })
}

func TestLock_FilesystemWithoutLocks(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOLCK, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			failingFlock(t, errno)
			path := filepath.Join(t.TempDir(), "x.lock")

			ok, err := New(path).TryAcquire()

			assert.False(t, ok)
			assert.ErrorIs(t, err, errors.ErrUnsupported)
			assert.NoFileExists(t, path, "nothing is left to probe")

			// One an earlier run left is held by nobody.
			require.NoError(t, os.WriteFile(path, nil, 0o644))
			held, err := Probe(path)
			assert.NoError(t, err)
			assert.False(t, held)
			assert.False(t, Held(path))
		})
	}
}

// What it cannot tell about counts as held.
func TestLock_ProbeThatCannotTell(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	failingFlock(t, syscall.EIO)

	held, err := Probe(path)

	assert.False(t, held)
	assert.ErrorIs(t, err, syscall.EIO)
	assert.True(t, Held(path))

	if os.Geteuid() == 0 {
		return
	}
	require.NoError(t, os.Chmod(path, 0o000))
	_, err = Probe(path)
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.True(t, Held(path), "another user's lock may be held")
}

// A shared lock on a filesystem without locks: a writer cannot be seen, so
// the file is not reported as borrowed.
func TestLock_BorrowWithoutLocks(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOLCK, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			prev := flockShared
			flockShared = func(*os.File) (bool, error) { return false, errno }
			t.Cleanup(func() { flockShared = prev })
			path := filepath.Join(t.TempDir(), ".cargo-lock")
			require.NoError(t, os.WriteFile(path, nil, 0o644))

			release, ok, err := Borrow(path)

			assert.False(t, ok)
			assert.Nil(t, release)
			assert.ErrorIs(t, err, errors.ErrUnsupported)
			assert.FileExists(t, path, "another program's file")
		})
	}
}
