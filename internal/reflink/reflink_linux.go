package reflink

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// File clones the file src to dst, which must not exist, keeping its mode
// and modification time (the FICLONE ioctl: btrfs, XFS with reflink, ...).
func File(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			// The open mode was narrowed and the file is new: restore both.
			if err = os.Chmod(dst, info.Mode().Perm()); err == nil {
				err = os.Chtimes(dst, info.ModTime(), info.ModTime())
			}
		}
		if err != nil {
			_ = os.Remove(dst)
		}
	}()

	err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd()))
	for _, unsupported := range []error{unix.EOPNOTSUPP, unix.ENOTTY, unix.EXDEV, unix.EINVAL, unix.ENOSYS} {
		if errors.Is(err, unsupported) {
			return fmt.Errorf("%w: %s: %w", ErrUnsupported, dst, err)
		}
	}
	if err != nil {
		return fmt.Errorf("clone %s to %s: %w", src, dst, err)
	}
	return nil
}
