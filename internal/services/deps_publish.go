package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/afero"
	"hop.top/git/internal/output"
)

// Worktrees with one lockfile share one store install, which one run at a
// time makes: it holds the install's make lock (<key>.make) from before
// its install until the result is in the store, and the others wait and
// link it. Every change to a store install happens under that lock.
//
// An install that stays in its worktree has nothing to wait for, so runs
// known to make one do not take the lock: pip, uv and pnpm installs, and
// those for a key an earlier install turned out local for (localDir). That
// is only a hint: an install that can be shared after all still goes to the
// store under the lock.
//
// An install is put in the store whole: moved to a directory beside it
// (stagingSuffix), then renamed into place. A present, intact one is never
// replaced or removed.

const (
	// localDir is the store directory recording, by keyID, the installs
	// found to stay local.
	localDir = ".local"
	// stagingSuffix names the directory an install is moved to beside its
	// place in the store, retiredSuffix the damaged one it replaces.
	stagingSuffix = ".new-"
	retiredSuffix = ".old-"
)

// gaveUp holds the make locks this process has given up waiting for. A
// command sets up the same install more than once (add and then its
// environment start, doctor --fix for each worktree), and a hung run must
// not cost it the whole wait each time.
var gaveUp sync.Map

// errInstallLost: a failed move left a finished install nowhere usable.
var errInstallLost = errors.New("could not move the install back")

// renameInStore renames within the store; tests replace it.
var renameInStore = afero.Fs.Rename

// errLockfileChanged: the lockfile changed while the run waited, so what
// it would install now is another store install.
var errLockfileChanged = errors.New("lockfile changed while waiting")

// entryLock is a run's hold on the make lock of one store install.
type entryLock struct {
	m       *DepsManager
	depsKey string
	dir     string // the worktree, whose git config sets the wait
	release func()
}

// lock takes the make lock, waiting up to makeWait for the run holding it,
// or not at all once this process has given that wait up. It does nothing
// when already held.
func (l *entryLock) lock() error {
	if l.release != nil {
		return nil
	}
	name := makeLockName(l.depsKey)
	path := l.m.lockPath(name)
	what := "another git-hop run installing " + l.depsKey
	wait, limit := makeWait(l.dir), "no time limit"
	if wait != noLimit {
		limit = "gives up after " + wait.String()
	}
	announce := func() {
		output.NoteAlways("Waiting for %s (Ctrl-C stops and leaves the worktree unfinished; %s)...", what, limit)
	}
	_, again := gaveUp.Load(path)
	if again {
		wait, announce = 0, nil
	}
	release, err := l.m.lockWithin(wait, name, what, CauseInstalling, announce)
	if errors.Is(err, ErrDepsBusy) {
		if again {
			return fmt.Errorf("%w: gave up on it earlier, not waiting again", err)
		}
		gaveUp.Store(path, true)
		return fmt.Errorf("%w after %s", err, wait)
	}
	if err != nil {
		return err
	}
	gaveUp.Delete(path)
	l.release = release
	return nil
}

func (l *entryLock) unlock() {
	if l.release != nil {
		l.release()
		l.release = nil
	}
}

func (m *DepsManager) localMarkPath(depsKey string) string {
	return filepath.Join(DepsStorePath(m.RepoPath), localDir, keyID(depsKey))
}

// installsLocally reports whether pm's install for depsKey is expected to
// stay in the worktree.
func (m *DepsManager) installsLocally(depsKey string, pm PackageManager) bool {
	if pm.Name == "pip" || pm.Name == "pnpm" || pm.builtinUV {
		return true
	}
	ok, _ := afero.Exists(m.fs, m.localMarkPath(depsKey))
	return ok
}

// noteLocal records that an install for depsKey stayed local. A failure
// only means later runs wait for one another to find that out again.
func (m *DepsManager) noteLocal(depsKey string) {
	path := m.localMarkPath(depsKey)
	if m.fs.MkdirAll(filepath.Dir(path), 0o755) == nil {
		_ = afero.WriteFile(m.fs, path, []byte(depsKey+"\n"), 0o644)
	}
}

// keepLocal marks the install at worktreeDeps as the worktree's own.
func (m *DepsManager) keepLocal(worktreeDeps, hash string) error {
	if err := writeLocalMarker(m.fs, worktreeDeps, hash); err != nil {
		return fmt.Errorf("failed to mark local install %s: %w", worktreeDeps, err)
	}
	return nil
}

// publishInstall puts the install made at built, a worktree's DepsDir, in
// the store as entry's install. Where another run has put a shareable one
// there meanwhile, that one stays and built is removed. A run that did not
// hold the make lock and cannot get it, or cannot move its install into the
// store, keeps it in the worktree instead, and publishInstall reports so.
func (m *DepsManager) publishInstall(entry *entryLock, built, hash string) (bool, error) {
	if err := entry.lock(); err != nil {
		if _, locked := lockCause(err); !locked {
			return false, err
		}
		output.Warn("keeping %s in the worktree: %v", built, err)
		return true, m.keepLocal(built, hash)
	}
	defer entry.unlock()

	dest := m.getDepsPath(entry.depsKey)
	shareable, err := m.shareableInstall(dest)
	if err != nil {
		return false, err
	}
	if shareable {
		if err := m.fs.RemoveAll(built); err != nil {
			return false, fmt.Errorf("failed to remove %s: %w", built, err)
		}
	} else if err := m.storeInstall(built, dest); err != nil {
		if errors.Is(err, errInstallLost) {
			return false, fmt.Errorf("failed to relocate %s into shared cache: %w", built, err)
		}
		output.Warn("keeping %s in the worktree: it could not be moved into the shared store: %v", built, err)
		return true, m.keepLocal(built, hash)
	}
	_ = m.fs.Remove(m.localMarkPath(entry.depsKey))
	return false, nil
}

// storeInstall moves the install at built to dest, whole, replacing a
// damaged or unshareable one there, and records its entries. Where it
// fails, the install is back at built and the store as it was, unless the
// error is errInstallLost. The caller holds dest's make lock.
func (m *DepsManager) storeInstall(built, dest string) error {
	// Left by runs killed here. Without locks another run may be using
	// them.
	if !m.warnedUnlocked {
		m.removeLeftovers(dest)
	}
	parent := filepath.Dir(dest)
	if err := m.fs.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	staging, err := afero.TempDir(m.fs, parent, filepath.Base(dest)+stagingSuffix)
	if err != nil {
		return err
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = m.fs.RemoveAll(staging)
		}
	}()
	putBack := func(cause error) error {
		if err := RelocateDir(m.fs, staging, built); err != nil {
			keepStaging = true
			return fmt.Errorf("%w: %v; it is left at %s: %v", errInstallLost, cause, staging, err)
		}
		return cause
	}
	// Across filesystems this copies, so it cannot go to dest directly.
	if err := RelocateDir(m.fs, built, staging); err != nil {
		// Copied whole, but built is partly removed.
		if errors.Is(err, errSourceLeft) {
			return putBack(err)
		}
		return err
	}
	// Looked at again: the move can take minutes, and without locks
	// another run may have stored one meanwhile.
	if ok, err := m.shareableInstall(dest); err == nil && ok {
		return nil
	}

	retired := ""
	if exists, err := afero.Exists(m.fs, dest); err != nil {
		return putBack(err)
	} else if exists {
		retired = dest + retiredSuffix + strings.TrimPrefix(filepath.Base(staging), filepath.Base(dest)+stagingSuffix)
		if err := renameInStore(m.fs, dest, retired); err != nil {
			return putBack(err)
		}
	}
	// The record is in place before the install is, so a run killed here
	// never leaves an install without it or with another's. One with no
	// install beside it says nothing.
	record := InstallManifestPath(dest)
	previous, readErr := afero.ReadFile(m.fs, record)
	undo := func(cause error) error {
		_ = m.fs.Remove(record)
		if readErr == nil {
			_ = afero.WriteFile(m.fs, record, previous, 0o644)
		}
		if retired != "" {
			_ = renameInStore(m.fs, retired, dest)
		}
		return putBack(cause)
	}
	if err := m.fs.Remove(record); err != nil && !os.IsNotExist(err) {
		return undo(err)
	}
	if err := m.writeInstallManifest(dest, staging); err != nil {
		return undo(err)
	}
	if err := renameInStore(m.fs, staging, dest); err != nil {
		// Without locks another run may have got there first.
		if ok, _ := m.shareableInstall(dest); !ok {
			return undo(err)
		}
		if err := m.writeInstallManifest(dest, dest); err != nil {
			return err
		}
	}
	if retired != "" {
		_ = m.fs.RemoveAll(retired)
	}
	return nil
}

// removeLeftovers removes the staging and retired directories beside the
// install at dest.
func (m *DepsManager) removeLeftovers(dest string) {
	infos, err := afero.ReadDir(m.fs, filepath.Dir(dest))
	if err != nil {
		return
	}
	base := filepath.Base(dest)
	for _, info := range infos {
		name := info.Name()
		if strings.HasPrefix(name, base+stagingSuffix) || strings.HasPrefix(name, base+retiredSuffix) {
			_ = m.fs.RemoveAll(filepath.Join(filepath.Dir(dest), name))
		}
	}
}

// lockfileChanged reports whether the lockfile no longer has hash.
func (m *DepsManager) lockfileChanged(pm PackageManager, hash, lockfilePath string) (bool, error) {
	if lockfilePath == "" {
		return false, nil
	}
	now, err := pm.HashLockfile(m.fs, lockfilePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("failed to hash lockfile: %w", err)
	}
	return err == nil && now != hash, nil
}
