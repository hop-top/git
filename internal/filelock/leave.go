package filelock

import (
	"errors"
	"os"
)

// Leave drops the lock and leaves its file, with the note in it, as a run
// that dies does. Safe to call on a never-acquired lock.
func (l *Lock) Leave() error {
	if l.file == nil {
		return nil
	}
	err := errors.Join(unflock(l.file), l.file.Close())
	l.file = nil
	return err
}

// Note replaces what the lock file says, for ReadNote. The lock must be held.
func (l *Lock) Note(text string) error {
	if l.file == nil {
		return errors.New("lock is not held")
	}
	if err := l.file.Truncate(0); err != nil {
		return err
	}
	_, err := l.file.WriteAt([]byte(text), 0)
	return err
}

// ReadNote returns the note in the lock file at path, "" when there is none.
func ReadNote(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}
