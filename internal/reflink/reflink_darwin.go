package reflink

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// File clones the file src to dst, which must not exist, keeping its mode
// and modification time (clonefile(2), APFS).
func File(src, dst string) error {
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		return fmt.Errorf("%w: %s: %w", ErrUnsupported, dst, err)
	}
	if err != nil {
		return fmt.Errorf("clone %s to %s: %w", src, dst, err)
	}
	return nil
}
