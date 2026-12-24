//go:build !windows

package services_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/services"
)

// age makes everything at or below path look left alone for two hours.
func age(t *testing.T, path string) {
	t.Helper()
	then := time.Now().Add(-2 * time.Hour)
	require.NoError(t, filepath.Walk(path, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, then, then)
	}))
}

// stored puts an install in the store that nothing records, with a manifest
// when finished, last changed two hours ago.
func (f lockFixture) stored(t *testing.T, key string, finished bool) string {
	t.Helper()
	path := filepath.Join(services.DepsStorePath(f.hopspace), key)
	require.NoError(t, os.MkdirAll(filepath.Join(path, "a"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(path, "a", "index"), []byte("x"), 0o644))
	if finished {
		require.NoError(t, os.WriteFile(services.InstallManifestPath(path), []byte(`{"entries":["a"]}`), 0o644))
		age(t, services.InstallManifestPath(path))
	}
	age(t, path)
	return path
}

func gc(t *testing.T, dm *services.DepsManager, worktrees map[string]string, dryRun bool) []string {
	t.Helper()
	removed, _, err := dm.GarbageCollect(worktrees, dryRun)
	require.NoError(t, err)
	return removed
}

func TestGC_CollectsInstallsTheRegistryLost(t *testing.T) {
	f := newLockFixture(t)
	lost := f.stored(t, "abc123/node_modules", true)
	unfinished := f.stored(t, "def456/node_modules", false)
	wt := f.node(t, "one")
	f.ensure(t, wt)
	require.NoError(t, os.Remove(registryFile(f.hopspace)))

	dm := f.manager(t, nil, nil)
	worktrees := map[string]string{"one": wt}
	want := []string{"abc123/node_modules", "def456/node_modules"}
	assert.ElementsMatch(t, want, gc(t, dm, worktrees, true))
	assert.DirExists(t, lost)
	assert.ElementsMatch(t, want, gc(t, dm, worktrees, false))

	assert.NoDirExists(t, lost)
	assert.NoFileExists(t, services.InstallManifestPath(lost))
	assert.NoDirExists(t, unfinished)
	assertLinked(t, wt)
	assert.Equal(t, []string{f.key(t, wt)}, registeredKeys(t, f.hopspace), "the linked one is recorded again")
}

// A run that is making an install holds its use lock.
func TestGC_KeepsAnUnrecordedInstallBeingMade(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)
	hash := f.hashOf(t, wt, "npm", "package-lock.json")
	path := f.stored(t, hash+"/node_modules", false)

	dm := f.manager(t, nil, nil)
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	require.Len(t, dm.Kept(), 1)
	assert.DirExists(t, path)
	require.NoError(t, first.finish())
}

// Without locks nothing says whether a run is making an install that was
// never finished.
func TestGC_WithoutLocksKeepsUnfinishedUnrecordedInstalls(t *testing.T) {
	f := newLockFixture(t)
	finished := f.stored(t, "abc123/node_modules", true)
	unfinished := f.stored(t, "def456/node_modules", false)
	t.Cleanup(services.SetLocksSupportedForTest(func(string) (bool, error) { return false, nil }))
	t.Cleanup(services.SetTryAcquireForTest(
		func(*filelock.Lock) (bool, error) { return false, errors.Join(errors.ErrUnsupported, syscall.ENOTSUP) },
		func(string) (bool, error) { return false, nil },
	))

	dm := f.manager(t, nil, nil)
	assert.Equal(t, []string{"abc123/node_modules"}, gc(t, dm, map[string]string{}, true))
	assert.Equal(t, []string{"abc123/node_modules"}, gc(t, dm, map[string]string{}, false))
	assert.NoDirExists(t, finished)
	assert.DirExists(t, unfinished)
	require.Len(t, dm.Kept(), 1)
	assert.Contains(t, dm.Kept()[0].Reason, "without file locks")
}

// Reading the store for a preview writes nothing to it, and says what
// stopped a check.
func TestGC_LockSupportCheckWritesNothing(t *testing.T) {
	f := newLockFixture(t)
	f.stored(t, "def456/node_modules", false)

	dm := f.manager(t, nil, nil)
	assert.Equal(t, []string{"def456/node_modules"}, gc(t, dm, map[string]string{}, true))
	assert.NoDirExists(t, filepath.Join(services.DepsStorePath(f.hopspace), ".locks"))

	t.Cleanup(services.SetLocksSupportedForTest(func(string) (bool, error) { return false, os.ErrPermission }))
	assert.Empty(t, gc(t, dm, map[string]string{}, true))
	require.Len(t, dm.Kept(), 1)
	assert.Contains(t, dm.Kept()[0].Reason, "cannot be checked: permission denied")
}

// A release that takes no locks moves an install in before it records it.
func TestGC_KeepsAnUnrecordedInstallChangedLately(t *testing.T) {
	f := newLockFixture(t)
	finished := f.stored(t, "abc123/node_modules", true)
	half := f.stored(t, "def456/node_modules", false)
	now := time.Now()
	for _, path := range []string{finished, half} {
		require.NoError(t, os.Chtimes(filepath.Join(path, "a", "index"), now, now))
	}

	dm := f.manager(t, nil, nil)
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	require.Len(t, dm.Kept(), 2)
	assert.Contains(t, dm.Kept()[0].Reason, "within the last hour")
	assert.DirExists(t, finished)
	assert.DirExists(t, half)
}

func TestGC_LeavesFoldersGitHopDidNotName(t *testing.T) {
	f := newLockFixture(t)
	users := []string{
		f.stored(t, "20261224/node_modules", false),
		f.stored(t, "abc123def456/node_modules", true),
		f.stored(t, "abc123.bak/node_modules", true),
		f.stored(t, "node_modules.20261224", true),
		f.stored(t, "abc123/node_modules.old-backup", false),
		f.stored(t, "abc123/node_modules.new-", false),
		f.stored(t, "abc123/node_modules.old-1a", false),
	}

	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(everyHub)
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	for _, path := range users {
		assert.DirExists(t, path)
	}
}

// everyHub is a link scope with every hub listed and none but this one.
func everyHub() services.LinkScope { return services.LinkScope{Complete: true} }

// Two --global clones share a store: a link from the other hub's worktree,
// whatever its lockfiles now are, keeps the install.
func TestGC_KeepsWhatAnotherHubsWorktreeLinks(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	f.ensure(t, wt)
	key := f.key(t, wt)
	require.NoError(t, os.Remove(filepath.Join(wt, "package-lock.json")))
	require.NoError(t, os.Remove(filepath.Join(wt, "package.json")))

	scope := services.LinkScope{Sharing: []string{wt}, Complete: true}
	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(func() services.LinkScope { return scope })
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	assert.Empty(t, dm.Kept())
	assertLinked(t, wt)

	scope = services.LinkScope{Complete: true, Unread: "the hub /x cannot be read"}
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	require.Len(t, dm.Kept(), 1)
	assert.Equal(t, scope.Unread, dm.Kept()[0].Reason)

	scope = services.LinkScope{Complete: true}
	assert.Equal(t, []string{key}, gc(t, dm, map[string]string{}, false))
}

// vendor is only the way to vendor/bundle, unless it was recorded as an
// install of its own.
func TestGC_UnrecordedInstallsNestedDepsDirs(t *testing.T) {
	f := newLockFixture(t)
	bundle := f.stored(t, "abc123/vendor/bundle", false)
	f.stored(t, "def456/vendor", true)
	wt := f.worktree(t, "one", map[string]string{"Gemfile": "\n", "Gemfile.lock": "\n"})
	require.NoError(t, os.MkdirAll(filepath.Join(wt, "vendor"), 0o755))
	require.NoError(t, os.Symlink(bundle, filepath.Join(wt, "vendor", "bundle")))

	dm := f.manager(t, nil, nil)
	assert.Equal(t, []string{"def456/vendor"}, gc(t, dm, map[string]string{"one": wt}, false))
	assert.FileExists(t, filepath.Join(bundle, "a", "index"))
}

// An install in the old layout may be linked from another hub: without the
// link scope it stays, recorded or not.
func TestGC_UnrecordedOldLayoutInstall(t *testing.T) {
	f := newLockFixture(t)
	path := f.stored(t, "node_modules.abc123", false)

	assert.Empty(t, gc(t, f.manager(t, nil, nil), map[string]string{}, false))
	assert.DirExists(t, path)

	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(everyHub)
	assert.Equal(t, []string{"node_modules.abc123"}, gc(t, dm, map[string]string{}, false))
	assert.NoDirExists(t, path)
}

func TestGC_StoreBookkeepingIsNoInstall(t *testing.T) {
	f := newLockFixture(t)
	for _, dir := range []string{".installing/node_modules", ".locks/node_modules", "notes/node_modules"} {
		f.stored(t, dir, false)
	}
	require.NoError(t, os.MkdirAll(filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "node_modules"), 0o755))

	assert.Empty(t, gc(t, f.manager(t, nil, nil), map[string]string{}, true))
}

// One install failing leaves the ones before it recorded.
func TestEnsureDeps_RecordsEachManagerAsItGoes(t *testing.T) {
	f := newLockFixture(t)
	// Whichever manager is second fails: their order is not fixed.
	for name, dir := range map[string]string{"npm": "node_modules", "composer": "vendor"} {
		f.tool(t, name, "#!/bin/sh\n[ -e .ran ] && exit 1\n: > .ran\nmkdir -p "+dir+"/a\necho x > "+dir+"/a/index\n")
	}
	wt := f.node(t, "one")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "composer.lock"), []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "composer.json"), []byte("{}\n"), 0o644))

	require.Error(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))
	assert.Len(t, registeredKeys(t, f.hopspace), 1)
}

func TestEnsureDeps_AFailedSaveStopsNoInstall(t *testing.T) {
	two := func(t *testing.T) (lockFixture, string) {
		f := newLockFixture(t)
		wt := f.node(t, "one")
		require.NoError(t, os.WriteFile(filepath.Join(wt, "composer.lock"), []byte("{}\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(wt, "composer.json"), []byte("{}\n"), 0o644))
		return f, wt
	}
	failing := func(t *testing.T, times int) {
		t.Cleanup(services.SetRegistryLockForTest(func(g filelock.Guard, fs afero.Fs, fn func() error) error {
			if times > 0 {
				times--
				return services.ErrRegistryLocked
			}
			return g.Do(fs, fn)
		}))
	}

	t.Run("once", func(t *testing.T) {
		f, wt := two(t)
		failing(t, 1)
		require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))
		assert.Len(t, registeredKeys(t, f.hopspace), 2)
	})
	t.Run("always", func(t *testing.T) {
		f, wt := two(t)
		failing(t, 100)
		require.ErrorIs(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"), services.ErrRegistryLocked)
		assert.Equal(t, 2, f.installs(t, wt))
	})
}

func TestDepsInUse(t *testing.T) {
	f := newLockFixture(t)
	fs := afero.NewOsFs()
	assert.Empty(t, services.DepsInUse(fs, f.hopspace))

	wt := f.node(t, "one")
	first := f.block(t, wt)
	assert.NotEmpty(t, services.DepsInUse(fs, f.hopspace))
	require.NoError(t, first.finish())
	assert.Empty(t, services.DepsInUse(fs, f.hopspace))

	unlock, err := f.manager(t, nil, nil).LockStoreForTest()
	require.NoError(t, err)
	assert.NotEmpty(t, services.DepsInUse(fs, f.hopspace), "env gc")
	unlock()

	lock := filepath.Join(services.DepsStorePath(f.hopspace), ".locks", "0123.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	t.Cleanup(services.SetTryAcquireForTest((*filelock.Lock).TryAcquire,
		func(string) (bool, error) { return false, os.ErrPermission }))
	why := services.DepsInUse(fs, f.hopspace)
	assert.Contains(t, why, lock)
	assert.Contains(t, why, "remove that file")
}

func (f lockFixture) hashOf(t *testing.T, wt, name, lockfile string) string {
	t.Helper()
	pm := services.PackageManager{Name: name}
	hash, err := pm.HashLockfile(afero.NewOsFs(), filepath.Join(wt, lockfile))
	require.NoError(t, err)
	return hash
}

// Composer's vendor is only the way to bundler's vendor/bundle while that is
// being published: staged beside it, not yet there.
func TestGC_KeepsABundleBeingPublished(t *testing.T) {
	f := newLockFixture(t)
	staging := f.stored(t, "abc123/vendor/bundle.new-123", false)
	record := services.InstallManifestPath(filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "vendor", "bundle"))
	require.NoError(t, os.WriteFile(record, []byte(`{"entries":["a"]}`), 0o644))
	age(t, filepath.Dir(staging))
	dm := f.manager(t, nil, nil)

	for _, lock := range []func() (func(), error){
		func() (func(), error) { return f.manager(t, nil, nil).LockMakeForTest("abc123/vendor/bundle") },
		func() (func(), error) { return f.useLock(t, "abc123/vendor/bundle"), nil },
	} {
		unlock, err := lock()
		require.NoError(t, err)
		assert.Empty(t, gc(t, dm, map[string]string{}, true))
		assert.Empty(t, gc(t, dm, map[string]string{}, false))
		assert.DirExists(t, staging)
		require.Len(t, dm.Kept(), 1)
		assert.Equal(t, "abc123/vendor/bundle.new-123", dm.Kept()[0].Key, "vendor itself is no install")
		unlock()
	}

	assert.Equal(t, []string{"abc123/vendor/bundle.new-123"}, gc(t, dm, map[string]string{}, false))
	assert.NoDirExists(t, staging)
}

// A recorded install is kept while one inside it is locked.
func TestGC_KeepsAFolderWithALockedInstallInside(t *testing.T) {
	f := newLockFixture(t)
	outer := f.stored(t, "abc123/vendor", true)
	unlock := f.useLock(t, "abc123/vendor/bundle")

	dm := f.manager(t, nil, nil)
	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	assert.DirExists(t, outer)

	unlock()
	assert.Equal(t, []string{"abc123/vendor"}, gc(t, dm, map[string]string{}, false))
}

func TestGC_CollectsWhatAKilledPublishLeft(t *testing.T) {
	f := newLockFixture(t)
	staged := f.stored(t, "abc123/node_modules.new-7", false)
	retired := f.stored(t, "abc123/node_modules.old-7", false)
	installed := f.stored(t, "def456/node_modules", true)
	beside := f.stored(t, "def456/node_modules.old-9", false)
	empty := filepath.Join(services.DepsStorePath(f.hopspace), "cafe01", "node_modules.new-1")
	require.NoError(t, os.MkdirAll(empty, 0o755))
	age(t, empty)
	fresh := f.stored(t, "beef02/node_modules.new-2", false)
	now := time.Now()
	require.NoError(t, os.Chtimes(fresh, now, now))
	users := f.stored(t, "20261224/node_modules.new-1", false)
	wt := f.node(t, "one")
	require.NoError(t, os.Symlink(installed, filepath.Join(wt, "node_modules")))

	unlock, err := f.manager(t, nil, nil).LockMakeForTest("abc123/node_modules")
	require.NoError(t, err)
	dm := f.manager(t, nil, nil)
	worktrees := map[string]string{"one": wt}
	assert.ElementsMatch(t, []string{"def456/node_modules.old-9", "cafe01/node_modules.new-1"}, gc(t, dm, worktrees, false))
	assert.DirExists(t, staged, "its key is being made")
	assert.DirExists(t, retired)
	unlock()

	assert.ElementsMatch(t, []string{"abc123/node_modules.new-7", "abc123/node_modules.old-7"}, gc(t, dm, worktrees, false))
	for _, gone := range []string{staged, retired, beside, empty, filepath.Join(services.DepsStorePath(f.hopspace), "abc123")} {
		assert.NoDirExists(t, gone)
	}
	assert.DirExists(t, installed)
	assert.DirExists(t, fresh)
	assert.DirExists(t, users)
}

// A run that waits for another's install saves a registry it loaded before
// the wait: what was recorded meanwhile stays.
func TestRegistry_WaiterKeepsWhatWasRecordedWhileItWaited(t *testing.T) {
	f := newLockFixture(t)
	t.Cleanup(services.SetMakeWaitForTest(time.Minute))
	one := f.node(t, "one")
	two := f.node(t, "two")
	other := f.worktree(t, "other", map[string]string{"package.json": "{}\n", "package-lock.json": `{"other":1}`})
	first := f.block(t, one)
	var during bool
	t.Cleanup(services.SetOnLockBusyForTest(func(string) {
		if during {
			return
		}
		during = true
		f.ensure(t, other)
		require.NoError(t, first.finish())
	}))

	f.ensure(t, two)

	require.True(t, during, "the second run did not wait")
	assert.ElementsMatch(t, []string{f.key(t, one), f.key(t, other)}, registeredKeys(t, f.hopspace))
	registry := loadRegistry(t, f.hopspace)
	assert.ElementsMatch(t, []string{"one", "two"}, registry.Entries[f.key(t, one)].UsedBy)
}

// useLock holds the use lock a run installing or linking depsKey holds.
func (f lockFixture) useLock(t *testing.T, depsKey string) func() {
	t.Helper()
	sum := sha256.Sum256([]byte(depsKey))
	lock := filelock.New(filepath.Join(services.DepsStorePath(f.hopspace), ".locks", fmt.Sprintf("%x.0000000000000000.use", sum[:8])))
	require.NoError(t, os.MkdirAll(filepath.Join(services.DepsStorePath(f.hopspace), ".locks"), 0o755))
	held, err := lock.TryAcquire()
	require.NoError(t, err)
	require.True(t, held)
	return func() { require.NoError(t, lock.Release()) }
}

// A leftover is removed only as itself, by the rules that list it: not along
// with the install beside it.
func TestGC_KeepsAKeptLeftoverBesideACollectedInstall(t *testing.T) {
	f := newLockFixture(t)
	installed := f.stored(t, "abc123/node_modules", true)
	staging := f.stored(t, "abc123/node_modules.new-7", false)
	now := time.Now()
	require.NoError(t, os.Chtimes(filepath.Join(staging, "a", "index"), now, now))

	dm := f.manager(t, nil, nil)
	assert.Equal(t, []string{"abc123/node_modules"}, gc(t, dm, map[string]string{}, false))
	assert.NoDirExists(t, installed)
	assert.DirExists(t, staging)
	require.Len(t, dm.Kept(), 1)
	assert.Equal(t, "abc123/node_modules.new-7", dm.Kept()[0].Key)
}

// This hub's worktrees count whatever their lockfiles are.
func TestGC_KeepsWhatAWorktreeWithoutItsLockfileLinks(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	f.ensure(t, wt)
	require.NoError(t, os.Remove(filepath.Join(wt, "package-lock.json")))
	require.NoError(t, os.Remove(filepath.Join(wt, "package.json")))

	assert.Empty(t, gc(t, f.manager(t, nil, nil), map[string]string{"one": wt}, false))
	assertLinked(t, wt)
}

// An unreadable dependency folder keeps everything only in a worktree that
// can link into the store.
func TestGC_UnreadableDependencyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	f := newLockFixture(t)
	f.stored(t, "abc123/node_modules", true)
	other := t.TempDir()
	depsDir := filepath.Join(other, "node_modules")
	require.NoError(t, os.Mkdir(depsDir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(depsDir, 0o755) })

	scope := services.LinkScope{Worktrees: []string{other}, Complete: true}
	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(func() services.LinkScope { return scope })
	assert.Equal(t, []string{"abc123/node_modules"}, gc(t, dm, map[string]string{}, true), "another repository's")

	// An old-layout install can be linked from any repository's worktree.
	old := f.stored(t, "node_modules.abc123", false)
	assert.Equal(t, []string{"abc123/node_modules"}, gc(t, dm, map[string]string{}, true))
	require.Len(t, dm.Kept(), 1)
	assert.Equal(t, "node_modules.abc123", dm.Kept()[0].Key)
	assert.Contains(t, dm.Kept()[0].Reason, "make it readable")
	require.NoError(t, os.RemoveAll(old))

	for _, worktrees := range []map[string]string{{}, {"mine": other}} {
		scope = services.LinkScope{Sharing: []string{other}, Complete: true}
		assert.Empty(t, gc(t, dm, worktrees, true))
		require.Len(t, dm.Kept(), 1)
		assert.Contains(t, dm.Kept()[0].Reason, depsDir)
		assert.Contains(t, dm.Kept()[0].Reason, "make it readable")
	}
}

// What was listed can be gone by the time it is checked.
func TestGC_AVanishedLeftoverIsDroppedSilently(t *testing.T) {
	f := newLockFixture(t)
	staging := f.stored(t, "abc123/node_modules.new-7", false)
	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(func() services.LinkScope {
		require.NoError(t, os.RemoveAll(staging))
		return services.LinkScope{Complete: true}
	})

	assert.Empty(t, gc(t, dm, map[string]string{}, true))
	assert.Empty(t, dm.Kept())
}

// env gc previews, prompts, then removes: one listed in the preview can be
// gone by then.
func TestGC_ALeftoverGoneSinceThePreviewIsNotReported(t *testing.T) {
	f := newLockFixture(t)
	staging := f.stored(t, "abc123/node_modules.new-7", false)
	dm := f.manager(t, nil, nil)
	require.Len(t, gc(t, dm, map[string]string{}, true), 1)

	require.NoError(t, os.RemoveAll(staging))

	assert.Empty(t, gc(t, dm, map[string]string{}, false))
	assert.Empty(t, dm.Kept())
}

// The walk of whole worktrees, which only old-layout installs need, holds
// no lock; a link put back after it is still seen.
func TestGC_WalksOldLayoutLinksWithoutTheStoreLock(t *testing.T) {
	f := newLockFixture(t)
	old := f.stored(t, "node_modules.abc123", false)
	other := f.stored(t, "node_modules.def456", false)
	wt := f.node(t, "one")

	var walked int
	t.Cleanup(services.SetOnOldLayoutWalkedForTest(func(roots int) {
		walked = roots
		unlock, err := f.manager(t, nil, nil).LockStoreForTest()
		require.NoError(t, err, "the store lock is free")
		unlock()
		require.NoError(t, os.Symlink(old, filepath.Join(wt, "node_modules")))
	}))
	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(func() services.LinkScope {
		return services.LinkScope{Worktrees: []string{wt}, Complete: true}
	})

	assert.Equal(t, []string{"node_modules.def456"}, gc(t, dm, map[string]string{}, false))
	assert.Equal(t, 1, walked, "walked before the lock")
	assert.DirExists(t, old)
	assert.NoDirExists(t, other)
}

// A worktree added after that walk is walked under the lock.
func TestGC_WalksAWorktreeAddedAfterTheOldLayoutWalk(t *testing.T) {
	f := newLockFixture(t)
	old := f.stored(t, "node_modules.abc123", false)
	other := f.stored(t, "node_modules.def456", false)
	scope := services.LinkScope{Worktrees: []string{f.node(t, "one")}, Complete: true}
	t.Cleanup(services.SetOnOldLayoutWalkedForTest(func(int) {
		late := f.node(t, "late")
		require.NoError(t, os.Mkdir(filepath.Join(late, "sub"), 0o755))
		require.NoError(t, os.Symlink(old, filepath.Join(late, "sub", "deps")))
		scope.Worktrees = append(scope.Worktrees, late)
	}))
	dm := f.manager(t, nil, nil)
	dm.SetLinkScopeLister(func() services.LinkScope { return scope })

	assert.Equal(t, []string{"node_modules.def456"}, gc(t, dm, map[string]string{}, false))
	assert.DirExists(t, old)
	assert.NoDirExists(t, other)
}

// lstatCounter is the OS filesystem counting what is looked at.
type lstatCounter struct {
	afero.OsFs
	looked map[string]int
}

func (c *lstatCounter) LstatIfPossible(path string) (os.FileInfo, bool, error) {
	c.looked[path]++
	return c.OsFs.LstatIfPossible(path)
}

// Three managers share node_modules, and a worktree is listed both as this
// hub's and among the sharing ones: each folder is still read once.
func TestGC_ReadsEachDependencyFolderOnce(t *testing.T) {
	f := newLockFixture(t)
	f.stored(t, "abc123/node_modules", true)
	one, two := f.node(t, "one"), f.node(t, "two")
	fs := &lstatCounter{looked: map[string]int{}}
	pms, err := services.LoadPackageManagers(nil)
	require.NoError(t, err)
	registry, err := services.LoadRegistry(fs, f.hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, f.hopspace, registry, pms, nil)
	dm.SetLinkScopeLister(func() services.LinkScope {
		return services.LinkScope{Sharing: []string{one, two, two}, Worktrees: []string{one, two}, Complete: true}
	})

	gc(t, dm, map[string]string{"one": one}, true)

	assert.Equal(t, 1, fs.looked[filepath.Join(one, "node_modules")])
	assert.Equal(t, 1, fs.looked[filepath.Join(two, "node_modules")])
}
