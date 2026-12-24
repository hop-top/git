package filelock

import "errors"

// Leave drops the lock and leaves its file, as a run that dies does: for a
// lock file that says, by being there unheld, that the work it guarded was
// not finished. Safe to call on a never-acquired lock.
func (l *Lock) Leave() error {
	if l.file == nil {
		return nil
	}
	err := errors.Join(unflock(l.file), l.file.Close())
	l.file = nil
	return err
}

// ShareWithChildren lets the processes started from now on hold the lock
// too: when this one dies, it stays held until the last of them has ended.
// Release and Leave drop it for all of them. It does nothing on Windows,
// where the lock ends with this process.
func (l *Lock) ShareWithChildren() error {
	if l.file == nil {
		return errors.New("lock is not held")
	}
	return inheritable(l.file)
}
