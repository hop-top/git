package filelock

import (
	"errors"
	"os"
)

// Borrow locks a lock file another program owns, such as Cargo's, shared:
// any number may borrow it at once, and none while its owner holds it
// exclusively, as a writer does. Unlike Lock, it neither creates the file
// nor removes it on release. A missing file has nothing to lock and
// succeeds. ok is false when it is held exclusively.
func Borrow(path string) (release func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return func() {}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	ok, err = tryFlockShared(f)
	if err != nil || !ok {
		_ = f.Close()
		return nil, false, err
	}
	return func() {
		_ = unflock(f)
		_ = f.Close()
	}, true, nil
}
