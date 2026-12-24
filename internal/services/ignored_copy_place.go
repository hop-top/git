package services

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
)

// stagePrefix starts the name of the folder in a new worktree that ignored
// entries are copied to before they are renamed into place. It holds a
// .gitignore that hides it from git status.
const stagePrefix = ".git-hop-copy-"

const stageIgnore = "*\n"

// entryPlacer copies planned entries into a worktree so that each appears
// there whole or not at all: a later add takes an entry it finds for one
// that is done.
type entryPlacer struct {
	fs    afero.Fs
	dst   string
	stage string // made by the first entry
}

// newEntryPlacer returns the placer for the worktree at dst, once what a run
// that died left there is removed.
func newEntryPlacer(fs afero.Fs, dst string) *entryPlacer {
	left, _ := afero.Glob(fs, filepath.Join(dst, stagePrefix+"*"))
	for _, dir := range left {
		if hidden, err := afero.ReadFile(fs, filepath.Join(dir, ".gitignore")); err == nil && string(hidden) == stageIgnore {
			_ = removeTree(dir)
		} else {
			_ = fs.Remove(dir) // only an empty one goes
		}
	}
	return &entryPlacer{fs: fs, dst: dst}
}

// place copies n from the worktree at src. Nothing of an entry that fails is
// put in place.
func (p *entryPlacer) place(n *copyNode, src string) error {
	if _, onDisk := p.fs.(*afero.OsFs); !onDisk {
		return n.copy(p.fs, src, p.dst)
	}
	if p.stage == "" {
		dir, err := afero.TempDir(p.fs, p.dst, stagePrefix)
		if err != nil {
			return err
		}
		p.stage = dir
		if err := afero.WriteFile(p.fs, filepath.Join(dir, ".gitignore"), []byte(stageIgnore), 0o644); err != nil {
			return err
		}
	}
	entry := filepath.Join(p.stage, "entry")
	defer func() { _ = removeTree(entry) }()
	staged, final := filepath.Join(entry, n.rel), filepath.Join(p.dst, n.rel)
	if err := p.fs.MkdirAll(filepath.Dir(staged), 0o755); err != nil {
		return err
	}
	if err := n.copy(p.fs, src, entry); err != nil {
		return err
	}
	if there, _ := lexists(p.fs, final); there {
		return errors.New("it is there by now")
	}
	return p.fs.Rename(staged, final)
}

func (p *entryPlacer) done() {
	if p.stage != "" {
		_ = removeTree(p.stage)
	}
}

// isStage reports whether rel, relative to a worktree, is a folder of an
// entryPlacer.
func isStage(rel string) bool { return strings.HasPrefix(rel, stagePrefix) }
