package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"

	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// hubTarget is the hub directory 'remove <target>' names from cwd, cleaned
// once so that every later step sees the same path, or "" when it names no
// hub. An error says why that hub is not removed: the cleaned path is
// another directory than the one target leads to, or a symlink to the hub.
func hubTarget(fs afero.Fs, cwd, target string) (string, error) {
	given := target
	if !filepath.IsAbs(given) {
		given = cwd + string(filepath.Separator) + given
	}
	cleaned := filepath.Clean(given)
	// Not filepath.Join, which would clean given.
	_, err := fs.Stat(given + string(filepath.Separator) + "hop.json")
	if err != nil && !hop.IsHub(fs, cleaned) {
		return "", nil
	}

	// ".." after a symlink leads elsewhere than the text reads.
	there, gerr := fs.Stat(given)
	read, cerr := fs.Stat(cleaned)
	if gerr != nil || cerr != nil || !os.SameFile(there, read) {
		return "", fmt.Errorf("%s and %s are not the same directory; pass the path of the hub itself", given, cleaned)
	}
	if info, err := lstat(fs, cleaned); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a symlink to the hub %s; pass that path to remove the hub, or delete the link itself",
			cleaned, state.ResolvePath(cleaned))
	}
	return cleaned, nil
}
