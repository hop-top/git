package services

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/state"
)

// The registry is not the only record of what the store holds: runs have
// lost each other's entries, and a run can die between installing and
// recording. env gc therefore also looks in the store itself.

// installHash is a lockfile hash as git-hop writes it in the store's
// names: the first six hex digits (HashLockfile), in every release.
var installHash = regexp.MustCompile(`^[0-9a-f]{6}$`)

// storedInstalls returns the keys of the installs in the store, in either
// layout, for the DepsDirs of the configured managers. Only names git-hop
// writes are looked at, anything else in the store being somebody's own.
// Empty directories hold nothing to collect and are left out.
func (m *DepsManager) storedInstalls() ([]string, error) {
	store := DepsStorePath(m.RepoPath)
	entries, err := afero.ReadDir(m.fs, store)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list %s: %w", store, err)
	}

	var keys []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() {
			continue
		}
		var found []string
		switch {
		case installHash.MatchString(name):
			found = m.installsUnder(name)
			// Listed even when empty.
			keys = append(keys, m.leftoversUnder(name)...)
		case m.isFlatInstall(name):
			found = []string{name}
		}
		for _, key := range found {
			ok, err := m.holdsContent(key)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to list %s: %w", m.getDepsPath(key), err)
			}
			if ok {
				keys = append(keys, key)
			}
		}
	}
	return keys, nil
}

// installsUnder returns the keys of the installs below the store's
// directory for one lockfile hash. One DepsDir can lie inside another
// (vendor/bundle, vendor): the outer is the install only if it was
// recorded as one, else it is just the way to the inner.
func (m *DepsManager) installsUnder(hash string) []string {
	var present []string
	for _, pm := range m.PackageManagers {
		key := pm.GetDepsKey(hash)
		if ok, _ := afero.DirExists(m.fs, m.getDepsPath(key)); ok && !slices.Contains(present, key) {
			present = append(present, key)
		}
	}
	return slices.DeleteFunc(slices.Clone(present), func(key string) bool {
		return slices.ContainsFunc(present, func(other string) bool {
			switch {
			case strings.HasPrefix(other, key+"/"):
				return !m.installRecorded(key)
			case strings.HasPrefix(key, other+"/"):
				return m.installRecorded(other)
			}
			return false
		})
	})
}

// innerKeys returns, for the DepsDirs that lie directly or further below
// depsKey's (vendor/bundle below vendor), their keys.
func (m *DepsManager) innerKeys(depsKey string) []string {
	hash, _, _ := strings.Cut(depsKey, "/")
	var inner []string
	for _, pm := range m.PackageManagers {
		if key := pm.GetDepsKey(hash); strings.HasPrefix(key, depsKey+"/") {
			inner = append(inner, key)
		}
	}
	return inner
}

// holdsContent reports whether the directory of depsKey holds anything of
// its own. What publishing an install below it leaves there (the staging
// and set-aside directories, the record) is not.
func (m *DepsManager) holdsContent(depsKey string) (bool, error) {
	names, err := entryNames(m.fs, m.getDepsPath(depsKey))
	if err != nil {
		return false, err
	}
	for _, inner := range m.innerKeys(depsKey) {
		// The part of inner just below depsKey.
		first, rest, _ := strings.Cut(strings.TrimPrefix(inner, depsKey+"/"), "/")
		names = slices.DeleteFunc(names, func(name string) bool {
			return rest == "" && (isLeftover(name, first) || name == filepath.Base(InstallManifestPath(first)))
		})
	}
	return len(names) > 0, nil
}

// isLeftover reports whether name is a staging or set-aside directory of the
// install named base beside it: storeInstall ends those names in digits.
func isLeftover(name, base string) bool {
	for _, suffix := range []string{stagingSuffix, retiredSuffix} {
		if n, ok := strings.CutPrefix(name, base+suffix); ok && n != "" && strings.Trim(n, "0123456789") == "" {
			return true
		}
	}
	return false
}

// leftoversUnder returns the keys of the directories that runs killed while
// publishing left below the store's directory for one lockfile hash.
func (m *DepsManager) leftoversUnder(hash string) []string {
	var found []string
	for _, pm := range m.PackageManagers {
		key := pm.GetDepsKey(hash)
		parent := path.Dir(key)
		infos, err := afero.ReadDir(m.fs, m.getDepsPath(parent))
		if err != nil {
			continue
		}
		for _, info := range infos {
			left := path.Join(parent, info.Name())
			if info.IsDir() && isLeftover(info.Name(), path.Base(key)) && !slices.Contains(found, left) {
				found = append(found, left)
			}
		}
	}
	return found
}

// publishedAs returns the key a leftover directory was being published as,
// else depsKey.
func (m *DepsManager) publishedAs(depsKey string) string {
	hash, _, ok := strings.Cut(depsKey, "/")
	if !ok {
		return depsKey
	}
	for _, pm := range m.PackageManagers {
		key := pm.GetDepsKey(hash)
		if path.Dir(key) == path.Dir(depsKey) && isLeftover(path.Base(depsKey), path.Base(key)) {
			return key
		}
	}
	return depsKey
}

// heldReason says why a run's locks keep the install or leftover depsKey,
// "" when none does: a lock on the install itself, or on one below it,
// which is staged inside its directory. uses is installUses's result.
func (m *DepsManager) heldReason(depsKey string, uses map[string]string) string {
	own := m.publishedAs(depsKey)
	for _, key := range append([]string{own}, m.innerKeys(own)...) {
		if reason := uses[keyID(key)]; reason != "" {
			return reason
		}
		held, err := probeLock(m.lockPath(makeLockName(key)))
		if err != nil {
			return fmt.Sprintf("cannot tell whether a run is making it: %v", err)
		}
		if held {
			return "another git-hop run is installing it"
		}
	}
	return ""
}

// isFlatInstall reports whether name is an install in the layout earlier
// releases wrote (flatDepsKey).
func (m *DepsManager) isFlatInstall(name string) bool {
	return slices.ContainsFunc(m.PackageManagers, func(pm PackageManager) bool {
		hash, ok := strings.CutPrefix(name, pm.flatDepsKey(""))
		return ok && installHash.MatchString(hash)
	})
}

// installRecorded reports whether the install depsKey names was finished:
// its manifest is written after it is.
func (m *DepsManager) installRecorded(depsKey string) bool {
	ok, _ := afero.Exists(m.fs, InstallManifestPath(m.getDepsPath(depsKey)))
	return ok
}

// addUnregistered gives the registry an entry without users for each
// install in the store it does not record. The entries count as loaded, so
// Save writes one only if a worktree turns out to use it. It returns the
// keys of the installs no run recorded making: those, and the ones
// recorded since only for a link found to them.
func (m *DepsManager) addUnregistered() (map[string]bool, error) {
	stored, err := m.storedInstalls()
	if err != nil {
		return nil, err
	}
	if m.Registry.base == nil {
		m.Registry.base = map[string]DepsEntry{}
	}
	// An entry an earlier listing added, for an install since gone, goes.
	for key := range m.listed {
		if !slices.Contains(stored, key) && m.Registry.Entries[key].LastUsed.IsZero() {
			delete(m.Registry.Entries, key)
			delete(m.Registry.base, key)
			delete(m.listed, key)
		}
	}
	if m.listed == nil {
		m.listed = map[string]bool{}
	}
	unregistered := map[string]bool{}
	for _, key := range stored {
		entry, ok := m.Registry.Entries[key]
		if !ok {
			entry = DepsEntry{UsedBy: []string{}}
			m.Registry.Entries[key] = entry
			m.Registry.base[key] = entry
			m.listed[key] = true
		}
		if entry.InstalledAt.IsZero() {
			unregistered[key] = true
		}
	}
	return unregistered, nil
}

// unrecordedQuiet is how long an install no run recorded must have been
// left unchanged before env gc takes it for abandoned: releases that take
// no locks move an install into the store before they record it.
const unrecordedQuiet = time.Hour

// unrecordedReason says why env gc keeps the install depsKey, which no run
// recorded, "" when nothing shows a run making it.
func (m *DepsManager) unrecordedReason(depsKey string) string {
	changed, file, err := m.lastChange(m.getDepsPath(depsKey))
	switch {
	case err != nil:
		return fmt.Sprintf("it is not recorded, and cannot be checked for a run making it: %v", err)
	case time.Since(changed) < unrecordedQuiet:
		return "it is not recorded and changed within the last hour, so a run may be making it"
	case m.installRecorded(depsKey):
		return ""
	}
	// Without locks nothing tells an unfinished install a run is making
	// from one a dead run left.
	const unfinished = "it is not recorded as finished, and "
	if _, onDisk := m.fs.(*afero.OsFs); !onDisk {
		return ""
	}
	if file == "" {
		file = m.getDepsPath(depsKey)
	}
	ok, err := locksSupported(file)
	switch {
	case err != nil:
		return unfinished + fmt.Sprintf("whether the file system has locks cannot be checked: %v", err)
	case !ok:
		return unfinished + "without file locks a run making it cannot be ruled out"
	}
	return ""
}

// locksSupported is filelock.Supported; tests replace it.
var locksSupported = filelock.Supported

// lastChange returns when anything at or below the install at path, or
// its record, was last changed, and one of its regular files.
func (m *DepsManager) lastChange(path string) (changed time.Time, file string, err error) {
	if info, err := m.fs.Stat(InstallManifestPath(path)); err == nil {
		changed = info.ModTime()
	}
	err = afero.Walk(m.fs, path, func(p string, info os.FileInfo, err error) error {
		// Gone since it was listed: nothing to date.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.ModTime().After(changed) {
			changed = info.ModTime()
		}
		if file == "" && info.Mode().IsRegular() {
			file = p
		}
		return nil
	})
	return changed, file, err
}

// LinkScope is what is known of the worktrees, of every hub, that can link
// into a store.
type LinkScope struct {
	// Worktrees are every worktree git-hop knows of, searched for links
	// into old-layout installs.
	Worktrees []string
	// Sharing are those of the hubs that can share the hopspace, searched
	// for links into any install.
	Sharing []string
	// Complete reports that Worktrees could be listed: without it
	// old-layout installs are not collected.
	Complete bool
	// Unread says which hub that may use the store cannot be read and what
	// to do about it, "" when all can; every install is then kept.
	Unread string
}

// SetLinkScopeLister gives GarbageCollect a way to list the other hubs'
// worktrees, asked each time it picks installs: two hubs can share a
// hopspace, and an install either links is in use.
func (m *DepsManager) SetLinkScopeLister(list func() LinkScope) { m.listLinkScope = list }

// onOldLayoutWalked runs between the walk for old-layout links and the
// store lock; tests replace it.
var onOldLayoutWalked = func(roots int) {}

// walkOldLayout does, before the store lock is taken, the walk of whole
// worktrees that old-layout installs need: it can take longer than other
// runs wait for the lock.
func (m *DepsManager) walkOldLayout(worktrees map[string]string, walked *oldLayoutWalk) error {
	if m.listLinkScope == nil {
		return nil
	}
	scope := m.listLinkScope()
	if !scope.Complete {
		return nil
	}
	stored, err := m.storedInstalls()
	if err != nil {
		return err
	}
	var paths []string
	for _, key := range append(stored, slices.Collect(maps.Keys(m.Registry.Entries))...) {
		if isFlatDepsKey(key) {
			paths = append(paths, m.getDepsPath(key))
		}
	}
	roots := slices.AppendSeq(slices.Clone(scope.Worktrees), maps.Values(worktrees))
	walked.walk(m.fs, roots, paths)
	return nil
}

// linkedElsewhere returns the keys the dependency folders of other hubs'
// worktrees link to; those of worktrees are the registry's rebuild's to
// read. The error names a folder, of this hub's or of a sharing one, that
// could not be read.
func (m *DepsManager) linkedElsewhere(worktrees map[string]string, scope LinkScope, oldLayout bool) (map[string]bool, error) {
	read := map[string]bool{}
	for _, root := range worktrees {
		read[state.ResolvePath(root)] = true
	}
	linked := map[string]bool{}
	unread := m.Registry.unchecked
	search := func(roots []string, sharing bool) {
		for _, root := range roots {
			if resolved := state.ResolvePath(root); !read[resolved] {
				read[resolved] = true
				keys, err := linkedIn(m.fs, m.RepoPath, root, m.PackageManagers)
				for _, key := range keys {
					linked[key] = true
				}
				if sharing && unread == nil {
					unread = err
				}
			}
		}
	}
	search(scope.Sharing, true)
	// Only an old-layout install can be linked from a hub that cannot
	// share the hopspace.
	if oldLayout {
		search(scope.Worktrees, false)
	}
	return linked, unread
}

// linkedIn returns the keys the dependency folders of the worktree at root
// link to, each folder read once. The error names one that cannot be read;
// the keys of the others are returned with it.
func linkedIn(fs afero.Fs, repoPath, root string, pms []PackageManager) (keys []string, unread error) {
	done := map[string]bool{}
	fail := func(dir string, err error) {
		if unread == nil {
			unread = fmt.Errorf("cannot check %s (%w): make it readable, or remove that worktree", dir, err)
		}
	}
	for _, pm := range pms {
		pm = pm.forWorktree(root)
		if done[pm.DepsDir] {
			continue
		}
		done[pm.DepsDir] = true
		depsDir := filepath.Join(root, pm.DepsDir)
		info, err := lstat(fs, depsDir)
		switch {
		case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			continue
		case err != nil:
			fail(depsDir, err)
			continue
		}
		if target, ok := readSymlink(fs, depsDir); ok {
			if key, ok := depsKeyOf(repoPath, target, pm); ok {
				keys = append(keys, key)
			}
			continue
		}
		if !info.IsDir() {
			continue
		}
		dir, err := fs.Open(depsDir)
		if err != nil {
			fail(depsDir, err)
			continue
		}
		_ = dir.Close()
		keys = append(keys, entryLinkedKeys(fs, repoPath, depsDir, pm)...)
	}
	return keys, unread
}

// vanished reports whether nothing is left of the install or leftover
// depsKey.
func (m *DepsManager) vanished(depsKey string) bool {
	_, err := lstat(m.fs, m.getDepsPath(depsKey))
	return errors.Is(err, os.ErrNotExist)
}

// DepsInUse says what shows a run installing into, or collecting, the
// dependency store of the hopspace at hopspacePath, and what to do about
// it, "" when nothing does: a held install lock, or one that cannot be
// checked.
func DepsInUse(fs afero.Fs, hopspacePath string) string {
	const again = "then run doctor --fix again"
	dir := filepath.Join(DepsStorePath(hopspacePath), locksDir)
	entries, err := afero.ReadDir(fs, dir)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("its install locks in %s cannot be listed (%v): make the folder readable, %s", dir, err, again)
	}
	for _, e := range entries {
		if e.Name() == registryLockName {
			continue
		}
		path := filepath.Join(dir, e.Name())
		held, err := probeLock(path)
		if err != nil {
			return fmt.Sprintf("the lock %s cannot be checked (%v): make sure no git-hop run is using this repository, remove that file, %s", path, err, again)
		}
		if held {
			return "another git-hop run is installing or collecting its dependencies: wait for it to finish, " + again
		}
	}
	return ""
}
