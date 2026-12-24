package services

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/afero"
)

// linkDeps lays worktreePath/<DepsDir> out entry by entry for the store's
// install for hash (GetDepsKey; see deps_entries.go), installing it first
// when the store has none intact and shareable. An install that cannot be
// shared (localReasonOf) stays in the worktree as a local install instead,
// marked with hash; one already marked with hash is left as it is.
//
// An install in the layout earlier releases wrote (flatDepsKey) is never
// reused or written: Node cannot resolve its packages from one another.
// A worktree still linking one is relinked here, and only here, once the
// new install is in place; the old install is left as it is.
//
// The install command writes ./<DepsDir> of the worktree, so whatever is
// there goes first (takeDownDepsDir): a link would let the install write
// into, or wipe, the install it points to. A local install stays: the
// package manager updates it in place. If the install or the links then
// fail, what was taken down is put back (restoreAfterFailure), so a failed
// attempt leaves the worktree linked as it was.
//
// Only one run at a time does this for a worktree's DepsDir
// (lockTarget), and only one makes a store install (entryLock);
// ErrDepsBusy when another still is after the wait.
func (m *DepsManager) linkDeps(worktreePath, branch string, pm PackageManager, hash, lockfilePath string) error {
	return m.linkDepsIf(nil, worktreePath, branch, pm, hash, lockfilePath)
}

// errSettled is linkDepsIf's error when there is nothing left to do.
var errSettled = errors.New("already set up")

// linkDepsIf is linkDeps for a repair: needed, asked once the directory is
// this run's, reports whether it still wants one. Another run may have set
// it up since it was judged.
func (m *DepsManager) linkDepsIf(needed func() bool, worktreePath, branch string, pm PackageManager, hash, lockfilePath string) error {
	depsDir := filepath.Join(worktreePath, pm.DepsDir)
	unlockTarget, err := m.lockTarget(depsDir, pm.GetDepsKey(hash))
	if err != nil {
		return err
	}
	defer unlockTarget()
	if needed != nil && !needed() {
		return errSettled
	}
	for {
		// Read again: a git pull during the wait changes what gets installed.
		if lockfilePath != "" {
			if hash, err = pm.HashLockfile(m.fs, lockfilePath); err != nil {
				return fmt.Errorf("failed to hash lockfile: %w", err)
			}
		}
		unlockUse, err := m.lockUse(depsDir, pm.GetDepsKey(hash))
		if err != nil {
			return err
		}
		err = m.linkDepsLocked(worktreePath, branch, pm, hash, lockfilePath)
		unlockUse()
		if !errors.Is(err, errLockfileChanged) {
			return err
		}
	}
}

func (m *DepsManager) linkDepsLocked(worktreePath, branch string, pm PackageManager, hash, lockfilePath string) error {
	depsKey := pm.GetDepsKey(hash)
	depsPath := m.getDepsPath(depsKey)
	depsDir := filepath.Join(worktreePath, pm.DepsDir)
	if m.userEnvironment(depsDir, pm) {
		m.skipped++
		return nil
	}

	cur, err := m.readDepsDir(depsDir, worktreePath, pm)
	if err != nil {
		return err
	}
	if marked, ok := readLocalMarker(m.fs, depsDir); cur.kind == depsDirLocal && ok && marked == hash && !m.pending(depsDir) {
		return nil
	}

	shareable, err := m.shareableInstall(depsPath)
	if err != nil {
		return err
	}

	// A single link to the install, as earlier releases made, is converted
	// by linking: npm ci through it would empty the install for every
	// worktree. Only the link is replaced; the install is read.
	link := func() error {
		if err := m.linkEntriesInto(depsPath, depsDir, cur); err != nil {
			return err
		}
		m.Registry.AddUsage(depsKey, branch)
		return nil
	}
	if shareable {
		return link()
	}

	// Before anything is taken down, so giving up leaves it all as it was.
	entry := &entryLock{m: m, depsKey: depsKey, dir: worktreePath}
	defer entry.unlock()
	if !m.installsLocally(depsKey, pm) {
		err := entry.lock()
		if errors.Is(err, ErrDepsBusy) {
			return fmt.Errorf("%w: %s in %s is not set up; run 'git hop doctor --fix' once that run has finished",
				err, pm.DepsDir, worktreePath)
		}
		if err != nil {
			return err
		}
		// The wait may have been long.
		if changed, err := m.lockfileChanged(pm, hash, lockfilePath); err != nil {
			return err
		} else if changed {
			return errLockfileChanged
		}
		if cur, err = m.readDepsDir(depsDir, worktreePath, pm); err != nil {
			return err
		}
		if shareable, err = m.shareableInstall(depsPath); err != nil {
			return err
		}
		if shareable {
			entry.unlock()
			return link()
		}
		if m.installsLocally(depsKey, pm) {
			entry.unlock()
		}
	}

	// Before anything is taken down for an install that cannot run.
	if tool, missing := pm.missingTool(worktreePath); missing {
		return fmt.Errorf("%w: %s", ErrBinaryNotFound, tool)
	}
	if err := m.takeDownDepsDir(depsDir, cur); err != nil {
		return err
	}
	stayed, err := m.installDeps(entry, worktreePath, pm, hash)
	if err != nil {
		return m.restoreAfterFailure(fmt.Errorf("failed to install deps: %w", err), depsDir, cur)
	}
	if stayed {
		return nil
	}
	m.Registry.UpdateEntryMetadata(depsKey, hash, filepath.Base(lockfilePath))
	if err := m.layEntryLinks(depsPath, depsDir); err != nil {
		return m.restoreAfterFailure(fmt.Errorf("failed to link deps: %w", err), depsDir, cur)
	}
	m.Registry.AddUsage(depsKey, branch)
	return nil
}

// shareableInstall reports whether the store has an install at depsPath
// to link to. One missing entries it was made with (emptied through a
// worktree's link, or crashed mid-install) is treated as missing and
// reinstalled, which repairs every worktree linked to it. One that must
// not be shared is never linked again.
func (m *DepsManager) shareableInstall(depsPath string) (bool, error) {
	intact, err := m.installIntact(depsPath)
	if err != nil {
		return false, fmt.Errorf("failed to check deps existence: %w", err)
	}
	if !intact {
		return false, nil
	}
	reason, err := m.storeLocalReason(depsPath)
	if err != nil {
		return false, fmt.Errorf("failed to check %s for links: %w", depsPath, err)
	}
	return reason == "", nil
}

// Unrepairable returns the program repairing issue needs and lacks: the
// repair has to install, and cannot.
func (m *DepsManager) Unrepairable(issue Issue) (string, bool) {
	if issue.Type == IssueSupersededLink {
		return "", false
	}
	pm := ResolveInstallCmd(issue.PM, m.HopspaceConfig, issue.Branch)
	if ok, err := m.shareableInstall(m.getDepsPath(pm.GetDepsKey(issue.ExpectedHash))); err != nil || ok {
		return "", false
	}
	return pm.missingTool(issue.WorktreePath)
}

// relinkAfterFailure puts back the link linkDeps took down before a step
// that then failed with cause, and returns cause. What the failed install
// left at symlinkPath goes first: cleanWorktreeDepsPath had cleared the
// path, so nothing else can be there. A failure to put the link back is
// reported with cause, but not wrapping it, so callers matching cause
// (ErrBinaryNotFound) do not mistake the pair for a skippable failure.
func (m *DepsManager) relinkAfterFailure(cause error, symlinkPath, previous string, linked bool) error {
	if !linked {
		return cause
	}
	err := m.fs.RemoveAll(symlinkPath)
	if err == nil {
		err = m.createSymlink(previous, symlinkPath)
	}
	if err != nil {
		return fmt.Errorf("%v; and could not restore %s -> %s: %w", cause, symlinkPath, previous, err)
	}
	return cause
}

// TargetName names the install the issue's symlink points to the way the
// store names installs: its key, e.g. "abc123/node_modules" in the current
// layout or "node_modules.abc123" in the old one.
func (i Issue) TargetName() string {
	depsDir := filepath.Clean(i.PM.DepsDir)
	if hashDir, ok := strings.CutSuffix(i.SymlinkTarget, string(filepath.Separator)+depsDir); ok && i.PM.DepsDir != "" {
		return filepath.ToSlash(filepath.Join(filepath.Base(hashDir), depsDir))
	}
	return filepath.Base(i.SymlinkTarget)
}

// flatDepsPaths returns where an install for hash in the layout earlier
// releases wrote may be: this store, then the legacy store when the
// hopspace has one (legacyDepsStorePath).
func (m *DepsManager) flatDepsPaths(pm PackageManager, hash string) []string {
	key := pm.flatDepsKey(hash)
	paths := []string{m.getDepsPath(key)}
	if legacy := legacyDepsStorePath(m.RepoPath); legacy != "" {
		paths = append(paths, filepath.Join(legacy, key))
	}
	return paths
}

// oldLayoutWalk is what walks of whole worktrees found linking into
// installs of the old layout. No run makes a new link into one, so a walk
// stays good while GarbageCollect takes the store lock; what a run can put
// back, a DepsDir it had taken down, is read again under it.
type oldLayoutWalk struct {
	looked map[string]bool // install paths the roots were searched for
	roots  map[string]bool // walked
	linked map[string]bool // install paths a link was found into
	// unread is why a root could not be walked through: every old-layout
	// install is then kept.
	unread error
}

// walk searches the roots not yet walked for links into paths. The first
// walk settles which paths are searched for.
func (w *oldLayoutWalk) walk(fs afero.Fs, roots, paths []string) {
	if w.roots == nil {
		w.looked, w.roots, w.linked = map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, path := range paths {
			w.looked[path] = true
		}
	}
	searched := slices.Collect(maps.Keys(w.looked))
	if len(searched) == 0 {
		return
	}
	for _, root := range uniquePaths(roots) {
		if w.roots[root] {
			continue
		}
		err := collectLinks(fs, root, searched, func(path, _ string) { w.linked[path] = true })
		if err != nil && w.unread == nil {
			w.unread = fmt.Errorf("%w: make it readable, or remove that worktree", err)
		}
		w.roots[root] = true
	}
}

// orphaned returns the keys of this store's installs no worktree links to:
// those the registry, rebuilt from worktrees, has no user for, less the
// old-layout ones walked finds linked. Those are collected only with every
// hub's worktrees listed (scope): hubs whose paths end the same way could
// share one with the hub collecting.
func (m *DepsManager) orphaned(worktrees map[string]string, scope LinkScope, walked *oldLayoutWalk) ([]string, error) {
	if err := m.Registry.RebuildFromWorktrees(m.fs, worktrees, m.PackageManagers, m.RepoPath); err != nil {
		return nil, fmt.Errorf("failed to rebuild registry: %w", err)
	}

	var orphaned, flat []string
	for _, key := range m.Registry.GetOrphaned() {
		if isFlatDepsKey(key) {
			flat = append(flat, key)
			continue
		}
		orphaned = append(orphaned, key)
	}
	if len(flat) == 0 || !scope.Complete {
		return orphaned, nil
	}

	paths := make([]string, 0, len(flat))
	for _, key := range flat {
		paths = append(paths, m.getDepsPath(key))
	}
	roots := slices.AppendSeq(slices.Clone(scope.Worktrees), maps.Values(worktrees))
	walked.walk(m.fs, roots, paths)
	for _, key := range flat {
		path := m.getDepsPath(key)
		if walked.looked[path] && !walked.linked[path] {
			orphaned = append(orphaned, key)
		}
	}
	return orphaned, nil
}

// removeInstall deletes the install depsKey names, and for a key in the
// current layout the hash directory above it once that is empty.
func (m *DepsManager) removeInstall(depsKey string) error {
	path := m.getDepsPath(depsKey)
	if err := m.fs.RemoveAll(path); err != nil {
		return err
	}
	if isFlatDepsKey(depsKey) {
		return nil
	}
	if err := m.fs.Remove(InstallManifestPath(path)); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = m.fs.Remove(m.localMarkPath(depsKey))
	store := DepsStorePath(m.RepoPath)
	for dir := filepath.Dir(path); isBelow(dir, store); dir = filepath.Dir(dir) {
		empty, err := afero.IsEmpty(m.fs, dir)
		if err != nil || !empty {
			break
		}
		if err := m.fs.Remove(dir); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
