//go:build !windows

package filelock

import (
	"os"

	"golang.org/x/sys/unix"
)

// inheritable clears close-on-exec, which os.OpenFile sets.
func inheritable(f *os.File) error {
	_, err := unix.FcntlInt(f.Fd(), unix.F_SETFD, 0)
	return err
}
