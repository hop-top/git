//go:build !darwin && !linux

package reflink

// File always reports ErrUnsupported on this platform.
func File(_, _ string) error {
	return ErrUnsupported
}
