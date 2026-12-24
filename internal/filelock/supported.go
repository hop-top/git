package filelock

import "os"

// Supported reports whether the file system holding the file at path has
// locks, with an error when it cannot tell (e.g. permission denied). It
// opens the file read only, takes a shared lock for a moment and writes
// nothing. A lock another process holds on it shows that locks work.
func Supported(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	ok, err := flockShared(f)
	if err != nil {
		if unsupported(err) {
			return false, nil
		}
		return false, err
	}
	if ok {
		_ = unflock(f)
	}
	return true, nil
}
