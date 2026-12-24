package services

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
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
//     exclude one another; env gc keeps an install any of them holds, or
//     might: a lock it cannot probe counts as held.
//   - store.lock: held by env gc while it picks and removes installs, and
//     by an install only while it takes its use lock, so that neither can
//     miss the other.
//   - <key>.make: the store install key is being made or replaced
//     (deps_publish.go). Its holder takes no other lock, so waiting for it
//     with the others held cannot deadlock. The runs waiting hold their
//     use locks, so env gc keeps the install.
//
// Lock order: <target>.lock, then store.lock, then the .use lock, then the
// .make lock; store.lock is dropped before .make is taken, and env gc holds
// store.lock and only probes the others. None of them is taken with a
// state or hopspace lock held, nor is one of those taken while waiting for
// them; doctor, moving a hopspace under its locks, only probes these.
//
// The registry lock (registry.lock, deps_registry_file.go) comes after all
// of them and nothing is taken while it is held. env gc takes it holding
// store.lock; a run recording its installs holds none of these, its .make
// locks gone, so no run waiting for one can be waiting on it.

const (
	locksDir      = ".locks"
	storeLockName = "store.lock"
)

// InstallWait bounds the wait for another run's lock. A run that reaches
// it leaves those dependencies to the other one. Tests shorten it.
var InstallWait = 10 * time.Second

// tryAcquire and probeLock are filelock's; tests replace them.
var (
	tryAcquire = (*filelock.Lock).TryAcquire
	probeLock  = filelock.Probe
)

// onLockBusy runs once when a lock is found held, before the wait for it.
// Tests replace it.
var onLockBusy = func(path string) {}

// ErrDepsBusy reports dependencies another git-hop run is still working on,
// ErrLockUnchecked a lock that could not be taken or probed, such as
// another user's lock file. Either way those dependencies are left alone.
var (
	ErrDepsBusy      = errors.New("gave up waiting for")
	ErrLockUnchecked = errors.New("cannot check the lock")
)

// LockCause says what kept a run off a dependency directory, in the words
// doctor's summary uses.
type LockCause string

const (
	CauseInstalling LockCause = "an install is running"
	CauseStore      LockCause = "git hop env gc is running"
	CauseUnchecked  LockCause = "a lock cannot be checked"
)

// lockError is why a lock was not taken.
type lockError struct {
	cause LockCause
	error
}

func (e *lockError) Unwrap() error { return e.error }

// lockCause returns what err says kept a lock from being taken; ok is false
// for any other error.
func lockCause(err error) (LockCause, bool) {
	var e *lockError
	if !errors.As(err, &e) {
		return "", false
	}
	return e.cause, true
}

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
// depsDir, with an error when it cannot tell.
func (m *DepsManager) installRunning(depsDir string) (bool, error) {
	return probeLock(m.lockPath(m.targetID(depsDir) + ".lock"))
}

// installUses returns, by keyID, why each store install with a use lock
// must be kept: the lock is held, or it cannot be told whether it is.
func (m *DepsManager) installUses() (map[string]string, error) {
	entries, err := afero.ReadDir(m.fs, m.lockPath(""))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	uses := map[string]string{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".use")
		if !ok {
			continue
		}
		id, _, _ := strings.Cut(name, ".")
		held, err := probeLock(m.lockPath(e.Name()))
		switch {
		case held:
			uses[id] = "another git-hop run is installing or linking it"
		case err != nil && uses[id] == "":
			uses[id] = fmt.Sprintf("cannot tell whether a run is using it: %v", err)
		}
	}
	return uses, nil
}

// lockFile is lockWithin for the locks held only briefly, or by a run on
// the same directory: it waits up to InstallWait.
func (m *DepsManager) lockFile(name, what string, cause LockCause) (func(), error) {
	return m.lockWithin(InstallWait, name, what, cause, func() { output.Note("Waiting for %s...", what) })
}

// lockWithin takes the lock name, waiting up to wait while another run
// holds it, and returns its release. what names that run's work, cause says
// it in doctor's words, and announce, if any, is called as a wait starts.
// Only a store on disk is shared with other processes; any other filesystem is
// this process's own and needs none. On a filesystem that has no locks the
// run goes on without one, after one warning.
func (m *DepsManager) lockWithin(wait time.Duration, name, what string, cause LockCause, announce func()) (func(), error) {
	if _, onDisk := m.fs.(*afero.OsFs); !onDisk {
		return func() {}, nil
	}
	path := m.lockPath(name)
	lock := filelock.New(path)
	deadline := time.Now().Add(wait)
	for waiting := false; ; {
		ok, err := tryAcquire(lock)
		if errors.Is(err, errors.ErrUnsupported) {
			if !m.warnedUnlocked {
				m.warnedUnlocked = true
				output.Warn("%s does not support file locks (%v): do not run git-hop commands on this repository at the same time",
					DepsStorePath(m.RepoPath), err)
			}
			return func() {}, nil
		}
		if err != nil {
			return nil, &lockError{CauseUnchecked, fmt.Errorf("%w %s: %w", ErrLockUnchecked, path, err)}
		}
		if ok {
			return func() { _ = lock.Release() }, nil
		}
		if !waiting && announce != nil {
			waiting = true
			announce()
			onLockBusy(path)
		}
		if wait != noLimit && time.Now().After(deadline) {
			return nil, &lockError{cause, fmt.Errorf("%w %s", ErrDepsBusy, what)}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockStore takes the store lock; holder names who has it when it is held.
// env gc holds it for long; an install only for a moment.
func (m *DepsManager) lockStore(holder string) (func(), error) {
	return m.lockFile(storeLockName, holder+" using the dependency store "+DepsStorePath(m.RepoPath), CauseStore)
}

// makeLockName is the lock of the run making the store install depsKey.
func makeLockName(depsKey string) string { return keyID(depsKey) + ".make" }

// beingMade reports whether a run is making the store install depsKey.
func (m *DepsManager) beingMade(depsKey string) bool {
	held, _ := probeLock(m.lockPath(makeLockName(depsKey)))
	return held
}

// lockTarget takes the lock of the install target depsDir, which is to get
// the store install depsKey.
func (m *DepsManager) lockTarget(depsDir, depsKey string) (func(), error) {
	what := "another git-hop run installing into " + depsDir
	// The run holding it may itself be waiting.
	if running, _ := m.installRunning(depsDir); running && m.beingMade(depsKey) {
		what = fmt.Sprintf("another git-hop run setting up %s, for which shared install %s is being made", depsDir, depsKey)
	}
	return m.lockFile(m.targetID(depsDir)+".lock", what, CauseInstalling)
}

// lockUse takes the use lock a run holding depsDir's target lock holds while
// it installs or links the store's depsKey.
func (m *DepsManager) lockUse(depsDir, depsKey string) (func(), error) {
	unlockStore, err := m.lockStore("git hop env gc")
	if err != nil {
		return nil, err
	}
	defer unlockStore()
	return m.lockFile(keyID(depsKey)+"."+m.targetID(depsDir)+".use", "git hop env gc checking "+depsKey, CauseStore)
}

// MakeWait bounds the wait for another run making a store install, which
// takes as long as the install does, when hop.deps.waitTimeout is not set.
var MakeWait = defaultMakeWait()

// noLimit is a lock wait that does not end.
const noLimit time.Duration = -1

func defaultMakeWait() time.Duration {
	secs, _ := strconv.Atoi(config.Default(config.KeyDepsWaitTimeout))
	return time.Duration(secs) * time.Second
}

// makeWait is how long a run in dir waits for another to make a store
// install: hop.deps.waitTimeout in seconds, 0 for no limit, else MakeWait.
func makeWait(dir string) time.Duration {
	secs, err := config.NewGitConfigIn(dir).GetInt(config.KeyDepsWaitTimeout)
	switch {
	case err != nil || secs < 0:
		return MakeWait
	case secs == 0:
		return noLimit
	}
	return time.Duration(secs) * time.Second
}
