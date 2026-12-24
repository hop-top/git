package cmd

import (
	"path/filepath"
	"strings"

	"hop.top/git/internal/state"
)

// cwdWithin reports whether cwd is dir or below it, with symlinks resolved
// in both: the shell's $PWD keeps the links the user came by (/var for
// /private/var on macOS), while git records worktrees without them.
func cwdWithin(cwd, dir string) bool {
	cwd, dir = state.ResolvePath(cwd), state.ResolvePath(dir)
	return cwd == dir || strings.HasPrefix(cwd, dir+string(filepath.Separator))
}
