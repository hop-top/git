package services

import (
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
)

// SetInstallWaitForTest sets how long a run waits for another's lock and
// returns a function that restores it.
func SetInstallWaitForTest(d time.Duration) func() {
	prev := InstallWait
	InstallWait = d
	return func() { InstallWait = prev }
}

// SetMakeWaitForTest sets how long a run waits for another to make a store
// install and returns a function that restores it.
func SetMakeWaitForTest(d time.Duration) func() {
	prev := MakeWait
	MakeWait = d
	return func() { MakeWait = prev }
}

// SetOnLockBusyForTest runs fn when a lock is found held, before the wait
// for it, and returns a function that restores the default.
func SetOnLockBusyForTest(fn func(string)) func() {
	prev := onLockBusy
	onLockBusy = fn
	return func() { onLockBusy = prev }
}

// LockStoreForTest takes the store lock, as env gc does while removing.
func (m *DepsManager) LockStoreForTest() (func(), error) { return m.lockStore("git hop env gc") }

// SetTryAcquireForTest replaces how a lock is taken and probed, as on a
// filesystem that answers otherwise, and returns a function that restores
// both.
func SetTryAcquireForTest(acquire func(*filelock.Lock) (bool, error), probe func(string) (bool, error)) func() {
	prevAcquire, prevProbe := tryAcquire, probeLock
	tryAcquire, probeLock = acquire, probe
	return func() { tryAcquire, probeLock = prevAcquire, prevProbe }
}

// LockMakeForTest takes the make lock of depsKey, as a run installing it
// does.
func (m *DepsManager) LockMakeForTest(depsKey string) (func(), error) {
	l := &entryLock{m: m, depsKey: depsKey}
	if err := l.lock(); err != nil {
		return nil, err
	}
	return l.unlock, nil
}

// SetRenameInStoreForTest replaces how the store renames and returns a
// function that restores it.
func SetRenameInStoreForTest(fn func(afero.Fs, string, string) error) func() {
	prev := renameInStore
	renameInStore = fn
	return func() { renameInStore = prev }
}
