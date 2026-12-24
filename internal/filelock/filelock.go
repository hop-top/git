// Package filelock provides an OS-level advisory lock on a file, and a
// helper that serialises a read-modify-write of a file shared by several
// git-hop processes.
package filelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Lock is an OS-level advisory lock on a file. TryAcquire fails
// immediately when another process holds the lock.
//
// The lock file exists only while the lock is held: TryAcquire creates
// it, Release unlinks it. A lock file that lingers after a run is
// indistinguishable from state to anything that scans the directory, so
// "released" means "gone". An abandoned process loses the lock when its
// handle closes; the stale file it leaves is harmless and is reclaimed
// by the next TryAcquire.
type Lock struct {
	path string
	file *os.File
}

// New creates a lock object for path. The file is not opened
// until TryAcquire is called.
func New(path string) *Lock {
	return &Lock{path: path}
}

// acquireAttempts bounds the mkdir/open/lock/verify loop in TryAcquire.
// Each retry only happens when a concurrent Release unlinked the file
// between our open and our lock, or the lock's directory was renamed or
// removed between our mkdir and our open (a hopspace move, or the
// removal of an emptied hopspace dir), which is rare and self-limiting.
const acquireAttempts = 5

// beforeOpen runs in TryAcquire between creating the lock's directory
// and opening the lock file. Tests replace it to remove the directory.
var beforeOpen = func(path string) {}

// flock and flockShared are tryFlock and tryFlockShared; tests replace them.
var (
	flock       = tryFlock
	flockShared = tryFlockShared
)

// TryAcquire attempts to acquire the lock without blocking. Returns
// (true, nil) on success, (false, nil) if another process holds it,
// or (false, err) on a real error (e.g. permission denied, mkdir failure).
// On a filesystem that has no locks (some NFS, SMB and FUSE mounts) the
// error matches errors.ErrUnsupported and no lock file is left.
func (l *Lock) TryAcquire() (bool, error) {
	for i := 0; i < acquireAttempts; i++ {
		if err := os.MkdirAll(filepath.Dir(l.path), 0755); err != nil {
			return false, fmt.Errorf("create lock dir: %w", err)
		}
		beforeOpen(l.path)
		_, statErr := os.Stat(l.path)
		created := errors.Is(statErr, os.ErrNotExist)
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_RDWR, 0644)
		if errors.Is(err, os.ErrNotExist) {
			// The directory went between our mkdir and our open.
			continue
		}
		if err != nil {
			return false, fmt.Errorf("open lock file: %w", err)
		}
		ok, err := flock(f)
		if err != nil {
			_ = f.Close()
			if !unsupported(err) {
				return false, err
			}
			// Nobody can hold it, and one left here would be probed
			// for ever after.
			if created {
				_ = removeIgnoringMissing(l.path)
			}
			return false, fmt.Errorf("%w: %w", errors.ErrUnsupported, err)
		}
		if !ok {
			_ = f.Close()
			return false, nil
		}
		// Unlink-on-release opens a window: the file we locked may have
		// been removed by the previous holder between our open and our
		// lock, in which case we hold a lock on an orphaned inode that
		// nobody else can see. Verify the path still names our inode.
		if sameInode(f, l.path) {
			l.file = f
			return true, nil
		}
		_ = unflock(f)
		_ = f.Close()
	}
	return false, errors.New("lock file or its directory kept changing underneath us")
}

// Release drops the lock and removes the lock file. Safe to call on a
// never-acquired lock.
//
// The unlink happens while the lock is still held so no other process
// can acquire the old inode after we let go; a waiter that already
// opened it detects the swap in TryAcquire. Where the platform refuses
// to unlink an open file (Windows), the removal is retried after close.
//
// A lock file the holder moved (a rename of its directory) is no longer
// at the path: the file there, if any, is another process's lock, taken
// since, and unlinking it would let a third process take the lock while
// that one holds it. Release then only drops its own lock; the file it
// holds is the mover's to remove, at its new path, before releasing.
func (l *Lock) Release() error {
	if l.file == nil {
		return nil
	}
	removed := !sameInode(l.file, l.path) || removeIgnoringMissing(l.path) == nil
	unErr := unflock(l.file)
	clErr := l.file.Close()
	l.file = nil
	var rmErr error
	if !removed {
		rmErr = removeIgnoringMissing(l.path)
	}
	return errors.Join(unErr, clErr, rmErr)
}

// Probe reports whether some process currently holds the lock at path,
// with an error when it cannot tell (e.g. permission denied). It never
// creates the file or its parent directory: a missing file is simply not
// held, and neither is one on a filesystem that has no locks.
func Probe(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	ok, err := flock(f)
	if err != nil {
		if unsupported(err) {
			return false, nil
		}
		return false, err
	}
	if ok {
		_ = unflock(f)
		return false, nil
	}
	return true, nil
}

// Held is Probe for cleanup passes, which tell a stale lock file from a
// live one before removing it: one it cannot tell about counts as held, so
// that nothing is removed.
func Held(path string) bool {
	held, err := Probe(path)
	return held || err != nil
}

func sameInode(f *os.File, path string) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	pi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return os.SameFile(fi, pi)
}

func removeIgnoringMissing(path string) error {
	err := os.Remove(path)
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}
