package services

import "time"

// SetInstallWaitForTest sets how long a run waits for another's lock and
// returns a function that restores it.
func SetInstallWaitForTest(d time.Duration) func() {
	prev := installWait
	installWait = d
	return func() { installWait = prev }
}

// SetOnLockBusyForTest runs fn when a lock is found held, before the wait
// for it, and returns a function that restores the default.
func SetOnLockBusyForTest(fn func(string)) func() {
	prev := onLockBusy
	onLockBusy = fn
	return func() { onLockBusy = prev }
}

// LockStoreForTest takes the store lock, as env gc does while removing.
func (m *DepsManager) LockStoreForTest() (func(), error) { return m.lockStore() }
