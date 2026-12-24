//go:build !windows

package services_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/output"
	"hop.top/git/internal/services"
)

// entries returns what is in the store beside and at the node_modules
// installs, by base name.
func (f lockFixture) entries(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(services.DepsStorePath(f.hopspace), "[^.]*", "*"))
	require.NoError(t, err)
	for i := range found {
		found[i] = filepath.Base(found[i])
	}
	return found
}

// waiting lets a run wait for another and runs fn once it does.
func waiting(t *testing.T, fn func()) {
	t.Helper()
	t.Cleanup(services.SetMakeWaitForTest(time.Minute))
	t.Cleanup(services.SetOnLockBusyForTest(func(string) { fn() }))
}

// arrived waits for a run to say it is waiting.
func arrived(t *testing.T, busy <-chan struct{}) {
	t.Helper()
	select {
	case <-busy:
	case <-time.After(30 * time.Second):
		t.Fatal("the run does not wait")
	}
}

// noLocks is a filesystem that has none.
func noLocks(t *testing.T) {
	t.Helper()
	t.Cleanup(services.SetTryAcquireForTest(
		func(*filelock.Lock) (bool, error) { return false, fmt.Errorf("%w: flock", errors.ErrUnsupported) },
		func(string) (bool, error) { return false, nil },
	))
}

func TestStoreEntry_SecondWorktreeWaitsAndLinks(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	waited := 0
	waiting(t, func() { waited++; require.NoError(t, first.finish()) })

	second := f.ensure(t, two)

	require.NoError(t, first.finish())
	assert.Equal(t, 1, waited)
	assert.Zero(t, second.Busy())
	assert.Zero(t, f.installs(t, two), "the install the first run made is linked")
	assertLinked(t, one)
	assertLinked(t, two)
}

func TestStoreEntry_FailedMakerLeavesTheOtherWorktreeItsInstall(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	waiting(t, func() { _ = first.fail() })

	second := f.ensure(t, two)

	require.Error(t, first.fail())
	assert.Zero(t, second.Busy())
	assert.Equal(t, 1, f.installs(t, two), "the next run makes the install")
	assertLinked(t, two)
	assert.ElementsMatch(t, []string{"node_modules", "node_modules.git-hop.json"}, f.entries(t))
}

// Without locks both runs install; neither removes what the other put in
// the store.
func TestStoreEntry_WithoutLocksAFailedRunRemovesOnlyItsOwn(t *testing.T) {
	f := newLockFixture(t)
	noLocks(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	f.ensure(t, two)

	require.Error(t, first.fail())

	assertLinked(t, two)
}

func TestStoreEntry_WithoutLocksAPresentInstallIsNotReplaced(t *testing.T) {
	f := newLockFixture(t)
	noLocks(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	f.ensure(t, two)
	mine := filepath.Join(two, "node_modules", "a", "added-since")
	require.NoError(t, os.WriteFile(mine, nil, 0o644))

	require.NoError(t, first.finish())

	assert.FileExists(t, mine, "the install the other run links stays")
	assertLinked(t, one)
	assertLinked(t, two)
	assert.ElementsMatch(t, []string{"node_modules", "node_modules.git-hop.json"}, f.entries(t))
}

func TestStoreEntry_GivingUpLeavesTheWorktreeAsItWas(t *testing.T) {
	f := newLockFixture(t)
	two := f.worktree(t, "two", map[string]string{"package.json": "{}\n", "package-lock.json": `{"old":1}`})
	f.ensure(t, two)
	before, err := os.Readlink(filepath.Join(two, "node_modules", "a"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(two, "package-lock.json"), []byte("{}\n"), 0o644))
	first := f.block(t, f.node(t, "one"))

	var second *services.DepsManager
	warnings := stderrOf(t, func() { second = f.ensure(t, two) })

	assert.Equal(t, 1, second.Busy())
	assert.Equal(t, 1, f.installs(t, two), "no second install for the lockfile being installed")
	after, err := os.Readlink(filepath.Join(two, "node_modules", "a"))
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Contains(t, warnings, "gave up waiting for another git-hop run installing")
	assert.Contains(t, warnings, "node_modules in "+two+" is not set up")
	assert.Contains(t, warnings, "git hop doctor --fix")
	assert.Contains(t, warnings, "Ctrl-C stops and leaves the worktree unfinished")
	require.NoError(t, first.finish())
}

func TestStoreEntry_LocalInstallsDoNotQueue(t *testing.T) {
	f := newLockFixture(t)
	local := func(branch string) string {
		wt := f.node(t, branch)
		require.NoError(t, os.WriteFile(filepath.Join(wt, "outward-link"), nil, 0o644))
		return wt
	}
	one, two, three, four := local("one"), local("two"), local("three"), local("four")
	first := f.block(t, one)

	// two and three wait for one.
	busy := make(chan struct{}, 8)
	waiting(t, func() { busy <- struct{}{} })
	second := f.start(t, two)
	arrived(t, busy)
	third := f.start(t, three)
	arrived(t, busy)
	// Once it turns out local, both install at once.
	require.NoError(t, first.finish())
	second.started(t)
	third.started(t)
	// A later run does not wait at all.
	t.Cleanup(services.SetMakeWaitForTest(0))
	last := f.ensure(t, four)

	assert.Zero(t, last.Busy())
	assert.Equal(t, 1, f.installs(t, four))
	require.NoError(t, second.finish())
	require.NoError(t, third.finish())
	for _, wt := range []string{one, two, three, four} {
		assert.FileExists(t, filepath.Join(wt, "node_modules", services.LocalInstallMarker))
	}
	assert.Empty(t, f.entries(t))
}

// pnpm installs are known to stay local before any has run.
func TestStoreEntry_PnpmInstallsDoNotWait(t *testing.T) {
	f := newLockFixture(t)
	pnpm := func(branch string) string {
		return f.worktree(t, branch, map[string]string{"package.json": "{}\n", "pnpm-lock.yaml": "a: 1\n"})
	}
	one, two := pnpm("one"), pnpm("two")
	first := f.block(t, one)

	second := f.ensure(t, two)

	assert.Zero(t, second.Busy())
	assert.Equal(t, 1, f.installs(t, two))
	require.NoError(t, first.finish())
}

// An install once found local that no longer is goes to the store, and
// later runs wait for one another again.
func TestStoreEntry_ShareableAfterAllIsStored(t *testing.T) {
	f := newLockFixture(t)
	one := f.node(t, "one")
	require.NoError(t, os.WriteFile(filepath.Join(one, "outward-link"), nil, 0o644))
	f.ensure(t, one)

	two := f.node(t, "two")
	f.ensure(t, two)
	assertLinked(t, two)

	require.NoError(t, os.RemoveAll(filepath.Join(services.DepsStorePath(f.hopspace), f.hashDir(t))))
	three, four := f.node(t, "three"), f.node(t, "four")
	first := f.block(t, three)
	assert.Equal(t, 1, f.ensure(t, four).Busy())
	require.NoError(t, first.finish())
}

// hashDir is the name of the store's only hash directory.
func (f lockFixture) hashDir(t *testing.T) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(services.DepsStorePath(f.hopspace), "[^.]*"))
	require.NoError(t, err)
	require.Len(t, found, 1)
	return filepath.Base(found[0])
}

func TestStoreEntry_KilledMakerBlocksNobody(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsInstall$")
	cmd.Env = append(os.Environ(), childHopspace+"="+f.hopspace, childWorktree+"="+one, "FAKE_NPM_KILL=1")
	out, err := cmd.CombinedOutput()
	require.ErrorContains(t, err, "killed", "the child must die mid-install: %s", out)
	// What one killed while moving an install across filesystems leaves.
	assert.Empty(t, f.entries(t), "a killed install leaves nothing in the store")
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("{}\n")))[:6]
	half := filepath.Join(services.DepsStorePath(f.hopspace), hash, "node_modules.new-123")
	require.NoError(t, os.MkdirAll(filepath.Join(half, "a"), 0o755))

	next := f.ensure(t, two)

	assert.Zero(t, next.Busy())
	assertLinked(t, two)
	assert.ElementsMatch(t, []string{"node_modules", "node_modules.git-hop.json"}, f.entries(t))
}

func TestStoreEntry_WaiterReadsTheLockfileAgain(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	waiting(t, func() {
		require.NoError(t, os.WriteFile(filepath.Join(two, "package-lock.json"), []byte(`{"pulled":1}`), 0o644))
		require.NoError(t, first.finish())
	})

	f.ensure(t, two)

	assert.Equal(t, 1, f.installs(t, two), "the pulled lockfile is installed")
	linkOne, err := os.Readlink(filepath.Join(one, "node_modules", "a"))
	require.NoError(t, err)
	linkTwo, err := os.Readlink(filepath.Join(two, "node_modules", "a"))
	require.NoError(t, err)
	assert.NotEqual(t, linkOne, linkTwo)
}

func TestStoreEntry_GCKeepsAnInstallWaitedFor(t *testing.T) {
	f := newLockFixture(t)
	wt, install := f.emptied(t)
	two := f.node(t, "two")
	first := f.block(t, wt)
	collected := false
	waiting(t, func() {
		dm := f.manager(t, nil, nil)
		removed, _, err := dm.GarbageCollect(map[string]string{}, false)
		require.NoError(t, err)
		assert.Empty(t, removed)
		assert.Len(t, dm.Kept(), 1)
		assert.DirExists(t, install)
		collected = true
		require.NoError(t, first.finish())
	})

	f.ensure(t, two)

	assert.True(t, collected)
	assertLinked(t, two)
}

// A run that did not wait, and then finds another making the store install
// it could fill, keeps its own in the worktree.
func TestStoreEntry_PublishingBusyKeepsTheInstallLocal(t *testing.T) {
	f := newLockFixture(t)
	one := f.node(t, "one")
	require.NoError(t, os.WriteFile(filepath.Join(one, "outward-link"), nil, 0o644))
	f.ensure(t, one)

	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("{}\n")))[:6]
	unlock, err := f.manager(t, nil, nil).LockMakeForTest(hash + "/node_modules")
	require.NoError(t, err)
	defer unlock()
	two := f.node(t, "two")

	var dm *services.DepsManager
	warnings := stderrOf(t, func() { dm = f.ensure(t, two) })

	assert.Zero(t, dm.Busy())
	assert.Contains(t, warnings, "in the worktree")
	assert.FileExists(t, filepath.Join(two, "node_modules", "a", "index"))
	assert.FileExists(t, filepath.Join(two, "node_modules", services.LocalInstallMarker))
	assert.Empty(t, f.entries(t))
}

func TestStoreEntry_AGivenUpWaitIsNotMadeAgain(t *testing.T) {
	f := newLockFixture(t)
	one, two, three := f.node(t, "one"), f.node(t, "two"), f.node(t, "three")
	first := f.block(t, one)
	waits := 0
	t.Cleanup(services.SetOnLockBusyForTest(func(string) { waits++ }))
	f.ensure(t, two)

	var again, fix *services.DepsManager
	warnings := stderrOf(t, func() {
		again = f.ensure(t, two)
		fix = f.manager(t, nil, nil)
		issues, err := fix.Audit(map[string]string{"three": three})
		require.NoError(t, err)
		require.NoError(t, fix.Fix(issues, false))
	})

	assert.Equal(t, 1, waits)
	assert.Equal(t, 1, again.Busy())
	assert.Len(t, fix.LeftBusy(), 1)
	assert.Equal(t, 2, strings.Count(warnings, "gave up on it earlier, not waiting again"), "%s", warnings)
	assert.NotContains(t, warnings, "Waiting for")
	require.NoError(t, first.finish())
}

func TestStoreEntry_WaitIsAnnouncedUnderQuiet(t *testing.T) {
	f := newLockFixture(t)
	first := f.block(t, f.node(t, "one"))
	two := f.node(t, "two")
	output.SetupLogger(output.ModeQuiet, false)
	t.Cleanup(func() { output.SetupLogger(output.ModeHuman, false) })

	warnings := stderrOf(t, func() { f.ensure(t, two) })

	assert.Equal(t, 1, strings.Count(warnings, "Waiting for another git-hop run installing"), "%s", warnings)
	require.NoError(t, first.finish())
}

func TestStoreEntry_WaitTimeoutSetting(t *testing.T) {
	for name, value := range map[string]string{"no limit": "0", "seconds": "3600"} {
		t.Run(name, func(t *testing.T) {
			f := newLockFixture(t)
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "hop.deps.waitTimeout")
			t.Setenv("GIT_CONFIG_VALUE_0", value)
			first := f.block(t, f.node(t, "one"))
			t.Cleanup(services.SetOnLockBusyForTest(func(string) { require.NoError(t, first.finish()) }))

			// The default is not to wait at all here.
			second := f.ensure(t, f.node(t, "two"))

			assert.Zero(t, second.Busy())
		})
	}
}

// A run waiting on a worktree that waits says what for.
func TestStoreEntry_SecondRunInAWaitingWorktree(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	first := f.block(t, one)
	busy := make(chan struct{}, 8)
	waiting(t, func() { busy <- struct{}{} })
	second := f.start(t, two)
	arrived(t, busy)
	t.Cleanup(services.SetOnLockBusyForTest(func(string) {}))

	issues, err := f.manager(t, nil, nil).Audit(map[string]string{"two": two})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, services.IssueInstalling, issues[0].Type)
	assert.NotEmpty(t, issues[0].Making)
	assert.False(t, issues[0].Repairing)
	warnings := stderrOf(t, func() { f.ensure(t, two) })
	assert.Contains(t, warnings, "for which shared install "+issues[0].Making+" is being made")

	require.NoError(t, first.finish())
	require.NoError(t, second.finish())
}

func TestStoreEntry_AuditSaysADamagedInstallIsBeingRepaired(t *testing.T) {
	f := newLockFixture(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	f.ensure(t, one)
	f.ensure(t, two)
	require.NoError(t, os.RemoveAll(filepath.Join(f.install(t), "a")))
	worktrees := map[string]string{"two": two}
	issues, err := f.manager(t, nil, nil).Audit(worktrees)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.Equal(t, services.IssueDamagedInstall, issues[0].Type)

	first := f.block(t, one)
	issues, err = f.manager(t, nil, nil).Audit(worktrees)

	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, services.IssueInstalling, issues[0].Type)
	assert.True(t, issues[0].Repairing)
	require.NoError(t, first.finish())
}

// install is the store's only node_modules install.
func (f lockFixture) install(t *testing.T) string {
	t.Helper()
	return filepath.Join(services.DepsStorePath(f.hopspace), f.hashDir(t), "node_modules")
}

// Without locks, another run stores the install while this one is still
// moving its own beside it.
func TestStoreEntry_WithoutLocksAnInstallStoredDuringTheMoveStays(t *testing.T) {
	f := newLockFixture(t)
	noLocks(t)
	one, two := f.node(t, "one"), f.node(t, "two")
	var mine string
	ran := false
	t.Cleanup(services.SetRelocateRenameForTest(func(src, dst string) error {
		if err := os.Rename(src, dst); err != nil || ran {
			return err
		}
		ran = true
		f.ensure(t, two)
		mine = filepath.Join(two, "node_modules", "a", "added-since")
		return os.WriteFile(mine, nil, 0o644)
	}))

	f.ensure(t, one)

	require.True(t, ran)
	assert.FileExists(t, mine, "the install the other run links stays")
	assertLinked(t, one)
	assert.ElementsMatch(t, []string{"node_modules", "node_modules.git-hop.json"}, f.entries(t))
}

// What a run killed as it renames the install into place would leave.
func TestStoreEntry_RecordIsWrittenBeforeTheInstallAppears(t *testing.T) {
	f := newLockFixture(t)
	wt, install := f.emptied(t)
	record := services.InstallManifestPath(install)
	require.NoError(t, os.WriteFile(record, []byte(`{"entries":["a","stale"]}`), 0o644))
	seen := false
	t.Cleanup(services.SetRenameInStoreForTest(func(fs afero.Fs, src, dst string) error {
		if dst == install {
			seen = true
			assert.NoDirExists(t, install)
			data, err := os.ReadFile(record)
			require.NoError(t, err)
			assert.JSONEq(t, `{"entries":["a"]}`, string(data))
		}
		return fs.Rename(src, dst)
	}))

	f.ensure(t, wt)

	assert.True(t, seen)
	assertLinked(t, wt)
}

// refuseStore fails the rename of a new install into place.
func refuseStore(t *testing.T) {
	t.Helper()
	t.Cleanup(services.SetRenameInStoreForTest(func(fs afero.Fs, src, dst string) error {
		if strings.Contains(src, ".new-") {
			return errors.New("no room")
		}
		return fs.Rename(src, dst)
	}))
}

func TestStoreEntry_AnInstallThatCannotBeStoredStaysInTheWorktree(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	refuseStore(t)

	var dm *services.DepsManager
	warnings := stderrOf(t, func() { dm = f.ensure(t, wt) })

	assert.Zero(t, dm.Busy())
	assert.Contains(t, warnings, "it could not be moved into the shared store: no room")
	assert.FileExists(t, filepath.Join(wt, "node_modules", "a", "index"))
	assert.FileExists(t, filepath.Join(wt, "node_modules", services.LocalInstallMarker))
	assert.Empty(t, f.entries(t))
}

func TestStoreEntry_AReplacementThatCannotBeStoredLeavesTheStoreAsItWas(t *testing.T) {
	f := newLockFixture(t)
	wt, install := f.emptied(t)
	require.NoError(t, os.WriteFile(filepath.Join(install, "kept"), nil, 0o644))
	before, err := os.ReadFile(services.InstallManifestPath(install))
	require.NoError(t, err)
	refuseStore(t)

	f.ensure(t, wt)

	assert.FileExists(t, filepath.Join(install, "kept"))
	after, err := os.ReadFile(services.InstallManifestPath(install))
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
	assert.FileExists(t, filepath.Join(wt, "node_modules", "a", "index"))
	assert.ElementsMatch(t, []string{"node_modules", "node_modules.git-hop.json"}, f.entries(t))
}
