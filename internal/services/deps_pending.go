package services

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/state"
)

// An install killed half way (Ctrl-C, power loss) leaves a virtual
// environment with no local install marker, which would pass for one of
// the user's. Every install is therefore recorded in the store before it
// runs, and the record removed once it is done or nothing of it is left.
// It is kept outside the worktree: uv refuses a directory holding only a
// marker, and removes it when it rebuilds an environment.

// pendingDir is the directory of the store holding the records.
const pendingDir = ".installing"

// pendingPath returns the record of an install into depsDir.
func (m *DepsManager) pendingPath(depsDir string) string {
	// Resolved, so one worktree spelled two ways has one record. Not
	// depsDir itself, which may be a link into the store.
	dir := filepath.Join(state.ResolvePath(filepath.Dir(depsDir)), filepath.Base(depsDir))
	sum := sha256.Sum256([]byte(dir))
	return filepath.Join(DepsStorePath(m.RepoPath), pendingDir, fmt.Sprintf("%x", sum[:8]))
}

// pending reports whether an install into depsDir was started and never
// finished.
func (m *DepsManager) pending(depsDir string) bool {
	data, err := afero.ReadFile(m.fs, m.pendingPath(depsDir))
	return err == nil && strings.TrimSpace(string(data)) != ""
}

func (m *DepsManager) beginInstall(depsDir string) error {
	path := m.pendingPath(depsDir)
	if err := m.fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return afero.WriteFile(m.fs, path, []byte(depsDir+"\n"), 0o644)
}

// endInstall removes the record of the install into depsDir. A record left
// behind only means the next install runs again, so failures are not
// reported. The records' directory stays: removing it once empty could take
// it from under another run writing a record.
func (m *DepsManager) endInstall(depsDir string) {
	_ = m.fs.Remove(m.pendingPath(depsDir))
}

// DropInstallRecords forgets the unfinished installs of the worktree at
// worktreePath, for when it is removed or a new one is made there: the
// environment found at that path later is not the one git-hop was
// building. Failures are not reported: a record left behind only makes the
// next install run again.
func DropInstallRecords(fs afero.Fs, hopspacePath, worktreePath string) {
	dir := filepath.Join(DepsStorePath(hopspacePath), pendingDir)
	records, err := afero.ReadDir(fs, dir)
	if err != nil {
		return
	}
	worktree := state.ResolvePath(worktreePath)
	for _, record := range records {
		path := filepath.Join(dir, record.Name())
		depsDir, err := afero.ReadFile(fs, path)
		if err != nil || !isBelow(state.ResolvePath(strings.TrimSpace(string(depsDir))), worktree) {
			continue
		}
		// Not the record of an install running now.
		if filelock.Held(filepath.Join(DepsStorePath(hopspacePath), locksDir, record.Name()+".lock")) {
			continue
		}
		_ = fs.Remove(path)
	}
}
