package cmd

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"hop.top/git/internal/state"
)

// cwdWithin reports whether the user, at cwd, is in dir or below it. cwd is
// read two ways, and either may say so: as spelled, which os.Getwd takes
// from $PWD when that names the current directory, and with its symlinks
// resolved. The first keeps a user who followed a link out of dir, such as
// one to a shared dependency; the second one who came into dir through a
// link. Directories are compared by identity, so letter case and aliases of
// a path do not matter; a dir that is gone has only its name to compare.
// The error says that the file system would not tell.
func cwdWithin(cwd, dir string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		resolved = state.ResolvePath(cwd) // cwd is gone, or unreadable
	}

	info, err := os.Stat(dir)
	switch {
	case isGone(err):
		return nameWithin(cwd, dir) || nameWithin(resolved, state.ResolvePath(dir)), nil
	case err != nil:
		return false, err
	}

	var unknown error
	for _, path := range []string{cwd, resolved} {
		for p := filepath.Clean(path); ; p = filepath.Dir(p) {
			parent, err := os.Stat(p)
			switch {
			case err == nil && os.SameFile(parent, info):
				return true, nil
			case err != nil && !isGone(err):
				unknown = err
			}
			if p == filepath.Dir(p) {
				break
			}
		}
	}
	return false, unknown
}

// isGone reports that there is nothing at the path that was looked up.
func isGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// nameWithin reports whether the name path is dir or under it.
func nameWithin(path, dir string) bool {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// keepForCwd says why the worktree at dir must stay for the sake of the
// user at cwd: inside when they are in it, and what stopped the check when
// it cannot be told. Empty when they are elsewhere.
func keepForCwd(cwd, dir, inside string) string {
	in, err := cwdWithin(cwd, dir)
	switch {
	case in:
		return inside
	case err != nil:
		return "cannot tell whether you are inside its worktree: " + err.Error()
	}
	return ""
}
