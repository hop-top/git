package filelock

import (
	"errors"
	"fmt"
	"os"
)

// Borrow locks a lock file another program owns, such as Cargo's, shared:
// any number may borrow it at once, and none while its owner holds it
// exclusively, as a writer does. Unlike Lock, it neither creates the file
// nor removes it on release. A missing file has nothing to lock and
// succeeds. ok is false when it is held exclusively. On a filesystem that
// has no locks the error matches errors.ErrUnsupported: whether a writer
// holds the file cannot be known.
func Borrow(path string) (release func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	ok, err = flockShared(f)
	if err != nil || !ok {
		_ = f.Close()
		if err != nil && unsupported(err) {
			err = fmt.Errorf("%w: %w", errors.ErrUnsupported, err)
		}
		return nil, false, err
	}
	return func() {
		_ = unflock(f)
		_ = f.Close()
	}, true, nil
}
