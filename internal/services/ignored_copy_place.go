package services

import (
	"errors"
	"path/filepath"

	"github.com/spf13/afero"
)

// newEntryPlacer returns place, which copies one planned entry into
// dstWorktree so that it appears there whole or not at all: a later add
// takes an entry it finds for one that is done. The copy is made where the
// target/ clone is (cargo_tmp.go) and renamed into place; what a run that
// died left there is removed first. Where that is not possible (another
// volume, a filesystem other than the disk) the entry is copied directly.
// done removes what place left behind.
func newEntryPlacer(fs afero.Fs, g StatusRunner, dstWorktree string, dryRun bool) (place func(n *copyNode, src string) error, done func()) {
	direct := func(n *copyNode, src string) error { return n.copy(fs, src, dstWorktree) }
	if _, onDisk := fs.(*afero.OsFs); !onDisk || dryRun {
		return direct, func() {}
	}
	root, err := cargoTmpRoot(g, dstWorktree)
	if err != nil {
		return direct, func() {}
	}
	sweepCargoTmp(root)
	tmp, done, err := newCargoTmp(root)
	if err != nil {
		return direct, func() {}
	}
	return func(n *copyNode, src string) error {
		staged, final := filepath.Join(tmp, n.rel), filepath.Join(dstWorktree, n.rel)
		if err := fs.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
			return direct(n, src)
		}
		copyErr := n.copy(fs, src, tmp)
		if there, _ := lexists(fs, final); there {
			return errors.New("it is there by now")
		}
		if fs.Rename(staged, final) != nil {
			return direct(n, src)
		}
		return copyErr
	}, done
}
