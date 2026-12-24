package services

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/output"
)

// Two git-hop runs must not work on one dependency directory at once: the
// second would take the half-made directory for an unfinished install,
// move it away or install over it, and remove the record the first run
// relies on. filelock.Lock files in <store>/.locks serialise them. They
// are OS locks, so a run that dies holds nothing.
//
//   - <target>.lock: one worktree's dependency directory (the install
//     target). Held from before the directory is read until it is
//     installed and in the store, or linked. Other worktrees and other
//     managers have other targets and install in parallel.
//   - <key>.<target>.use: the target is installing or linking the store
//     install key. One per target, so runs sharing an install do not
//     exclude one another; env gc keeps an install any of them holds.
//   - store.lock: held by env gc while it picks and removes installs, and
//     by an install only while it takes its use lock, so that neither can
//     miss the other.
//
// Lock order: <target>.lock, then store.lock, then the .use lock; env gc
// holds store.lock and only probes the others. None of them is taken with
// a registry, state or hopspace lock held, nor is one of those taken while
// waiting for them.

const (
	locksDir      = ".locks"
	storeLockName = "store.lock"
)

// installWait bounds the wait for another run's lock. A run that reaches
// it leaves those dependencies to the other one.
var installWait = 10 * time.Second

// onLockBusy runs once when a lock is found held, before the wait for it.
// Tests replace it.
var onLockBusy = func(path string) {}

// ErrDepsBusy reports dependencies another git-hop run is still working on.
var ErrDepsBusy = errors.New("gave up waiting for")

// lockPath returns the path of the lock file name in the store.
func (m *DepsManager) lockPath(name string) string {
	return filepath.Join(DepsStorePath(m.RepoPath), locksDir, name)
}

// targetID names the install target depsDir, as its pending record does.
func (m *DepsManager) targetID(depsDir string) string {
	return filepath.Base(m.pendingPath(depsDir))
}

func keyID(depsKey string) string {
	sum := sha256.Sum256([]byte(depsKey))
	return fmt.Sprintf("%x", sum[:8])
}

// installRunning reports, without waiting, whether a run is installing into
// depsDir.
func (m *DepsManager) installRunning(depsDir string) bool {
	return filelock.Held(m.lockPath(m.targetID(depsDir) + ".lock"))
}

// installInUse reports whether a run is installing or linking the store
// install depsKey.
func (m *DepsManager) installInUse(depsKey string) bool {
	entries, err := afero.ReadDir(m.fs, m.lockPath(""))
	if err != nil {
		return false
	}
	for _, e := range entries {
		match, _ := filepath.Match(keyID(depsKey)+".*.use", e.Name())
		if match && filelock.Held(m.lockPath(e.Name())) {
			return true
		}
	}
	return false
}

// lockFile takes the lock name, waiting up to installWait while another run
// holds it, and returns its release. what names that run's work. Only a
// store on disk is shared with other processes; any other filesystem is
// this process's own and needs none.
func (m *DepsManager) lockFile(name, what string) (func(), error) {
	if _, onDisk := m.fs.(*afero.OsFs); !onDisk {
		return func() {}, nil
	}
	path := m.lockPath(name)
	lock := filelock.New(path)
	deadline := time.Now().Add(installWait)
	for waiting := false; ; {
		ok, err := lock.TryAcquire()
		if err != nil {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if ok {
			return func() { _ = lock.Release() }, nil
		}
		if !waiting {
			waiting = true
			output.Note("Waiting for %s...", what)
			onLockBusy(path)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w %s", ErrDepsBusy, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockStore takes the store lock.
func (m *DepsManager) lockStore() (func(), error) {
	return m.lockFile(storeLockName, "another git-hop run using the dependency store "+DepsStorePath(m.RepoPath))
}

// lockInstall takes the locks an install of the store's depsKey into
// depsDir holds, and returns their release.
func (m *DepsManager) lockInstall(depsDir, depsKey string) (func(), error) {
	id := m.targetID(depsDir)
	unlockTarget, err := m.lockFile(id+".lock", "another git-hop run installing into "+depsDir)
	if err != nil {
		return nil, err
	}
	unlockStore, err := m.lockStore()
	if err != nil {
		unlockTarget()
		return nil, err
	}
	defer unlockStore()
	unlockUse, err := m.lockFile(keyID(depsKey)+"."+id+".use", "git hop env gc checking "+depsKey)
	if err != nil {
		unlockTarget()
		return nil, err
	}
	return func() {
		unlockUse()
		unlockTarget()
	}, nil
}
