// Package reflink makes copy-on-write clones of files: a new file sharing
// the source's blocks until either is written.
package reflink

import "errors"

// ErrUnsupported is File's error where the filesystem (or platform) cannot
// clone src to dst. Nothing is left at dst, and no byte copy is made.
var ErrUnsupported = errors.New("filesystem cannot clone files")
