//go:build !windows

package services_test

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/services"
)

// fakeBlockingNPM is npm ci and composer install: it logs the worktree it
// runs in and writes into the dependency folder. Where the test made the
// fifos <worktree>.go and .started, it then waits for a line on the first,
// having said so on the second.
const fakeBlockingNPM = `#!/bin/sh
dir=node_modules
[ "${0##*/}" = composer ] && dir=vendor
echo "${0##*/} $PWD" >> "$FAKE_LOG"
mkdir -p $dir/a
echo content > $dir/a/index
[ -z "$FAKE_NPM_KILL" ] || { kill -9 $PPID; exit 1; }
if [ -p "$PWD.go" ]; then
	exec 3< "$PWD.go"
	echo started > "$PWD.started"
	read line <&3
	[ -f $dir/a/index ] || exit 1
fi
`

type lockFixture struct{ pyFixture }

func newLockFixture(t *testing.T) lockFixture {
	t.Helper()
	f := lockFixture{newPyFixture(t)}
	f.tool(t, "npm", fakeBlockingNPM)
	f.tool(t, "composer", fakeBlockingNPM)
	f.tool(t, "docker", "#!/bin/sh\nexit 0\n")
	t.Cleanup(services.SetInstallWaitForTest(0))
	return f
}

func (f lockFixture) node(t *testing.T, branch string) string {
	t.Helper()
	return f.worktree(t, branch, map[string]string{"package.json": "{}\n", "package-lock.json": "{}\n"})
}

func (f lockFixture) ensure(t *testing.T, wt string) *services.DepsManager {
	t.Helper()
	dm := f.manager(t, nil, nil)
	require.NoError(t, dm.EnsureDeps(wt, filepath.Base(wt)))
	return dm
}

func (f lockFixture) installs(t *testing.T, wt string) int {
	t.Helper()
	return strings.Count(f.calls(t), " "+wt+"\n")
}

// running is an install stopped half way. finish lets it go on and returns
// its run's error.
type running struct {
	wt     string
	finish func() error
}

// block starts EnsureDeps for wt and returns once its package manager is in
// the middle of the install. Later installs in wt do not stop.
func (f lockFixture) block(t *testing.T, wt string) running {
	t.Helper()
	require.NoError(t, syscall.Mkfifo(wt+".go", 0o600))
	require.NoError(t, syscall.Mkfifo(wt+".started", 0o600))
	release, err := os.OpenFile(wt+".go", os.O_RDWR, 0)
	require.NoError(t, err)
	started, err := os.OpenFile(wt+".started", os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { release.Close(); started.Close() })

	dm := f.manager(t, nil, nil)
	done := make(chan error, 1)
	go func() { done <- dm.EnsureDeps(wt, filepath.Base(wt)) }()
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(started).ReadString('\n')
		line <- s
	}()
	select {
	case <-line:
	case err := <-done:
		t.Fatalf("the install did not start: %v", err)
	}
	require.NoError(t, os.Remove(wt+".go"))
	require.NoError(t, os.Remove(wt+".started"))

	var finished bool
	var result error
	finish := func() error {
		if !finished {
			finished = true
			_, err := release.WriteString("go\n")
			require.NoError(t, err)
			result = <-done
		}
		return result
	}
	t.Cleanup(func() { _ = finish() })
	return running{wt: wt, finish: finish}
}

func (f lockFixture) records(t *testing.T) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(services.DepsStorePath(f.hopspace), ".installing"))
	require.NoError(t, err)
	return entries
}

func assertLinked(t *testing.T, wt string) {
	t.Helper()
	_, err := os.Readlink(filepath.Join(wt, "node_modules", "a"))
	require.NoError(t, err, "node_modules must link into the store")
	assert.FileExists(t, filepath.Join(wt, "node_modules", "a", "index"))
}

func TestInstallLock_SecondRunLeavesARunningInstallAlone(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)

	second := f.ensure(t, wt)

	assert.Equal(t, 1, second.Busy())
	assert.Equal(t, 1, f.installs(t, wt), "no second install into the folder")
	assert.FileExists(t, filepath.Join(wt, "node_modules", "a", "index"), "the running install's files stay")
	assert.Len(t, f.records(t), 1, "the running install stays recorded")

	require.NoError(t, first.finish())
	assertLinked(t, wt)
	assert.Empty(t, f.records(t))
}

// The lockfile changed since: another store install, the same folder.
func TestInstallLock_SecondRunForAnotherLockfileLeavesItAlone(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "package-lock.json"), []byte(`{"next":1}`), 0o644))

	second := f.ensure(t, wt)

	assert.Equal(t, 1, second.Busy())
	assert.Equal(t, 1, f.installs(t, wt))
	require.NoError(t, first.finish())
}

func TestInstallLock_SecondRunWaitsThenLinks(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)
	t.Cleanup(services.SetInstallWaitForTest(time.Minute))
	waited := 0
	t.Cleanup(services.SetOnLockBusyForTest(func(string) {
		waited++
		require.NoError(t, first.finish())
	}))

	second := f.ensure(t, wt)

	assert.Equal(t, 1, waited)
	assert.Zero(t, second.Busy())
	assert.Equal(t, 1, f.installs(t, wt))
	assertLinked(t, wt)
}

func TestInstallLock_OtherWorktreesAndManagersInstallMeanwhile(t *testing.T) {
	f := newLockFixture(t)
	one := f.node(t, "one")
	first := f.block(t, one)

	two := f.worktree(t, "two", map[string]string{"package.json": "{}\n", "package-lock.json": `{"two":1}`})
	assert.Zero(t, f.ensure(t, two).Busy())
	assertLinked(t, two)

	// The same worktree, another manager.
	require.NoError(t, os.WriteFile(filepath.Join(one, "composer.lock"), []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(one, "composer.json"), []byte("{}\n"), 0o644))
	other := f.ensure(t, one)
	assert.Equal(t, 1, other.Busy(), "npm is still installing")
	assert.FileExists(t, filepath.Join(one, "vendor", "a", "index"), "composer is not held up")

	require.NoError(t, first.finish())
}

func TestInstallLock_AuditAndFixLeaveARunningInstall(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)
	dm := f.manager(t, nil, nil)
	worktrees := map[string]string{"one": wt}

	issues, err := dm.Audit(worktrees)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, services.IssueInstalling, issues[0].Type)
	assert.Equal(t, services.SeverityWarning, issues[0].Type.Severity())

	require.NoError(t, dm.Fix(issues, false))
	assert.Len(t, dm.LeftBusy(), 1)
	assert.Equal(t, 1, f.installs(t, wt))

	require.NoError(t, first.finish())
	issues, err = dm.Audit(worktrees)
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func TestInstallLock_StartEnvSaysAnInstallIsRunning(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "compose.yaml"), []byte("services: {}\n"), 0o644))
	first := f.block(t, wt)

	start := func() string {
		var progress bytes.Buffer
		target := services.EnvTarget{Root: wt, Branch: "one", HopspacePath: f.hopspace, Progress: &progress}
		require.NoError(t, services.StartEnv(afero.NewOsFs(), target, nil, nil))
		return progress.String()
	}
	during := start()
	assert.NotContains(t, during, "Dependencies ready.")
	assert.Contains(t, during, "Environment started successfully", "the start goes on")

	require.NoError(t, first.finish())
	assert.Contains(t, start(), "Dependencies ready.")
}

// TestHelperHoldsInstall is the run TestInstallLock_KilledRunHoldsNothing
// kills in the middle of its install.
func TestHelperHoldsInstall(t *testing.T) {
	if os.Getenv(childWorktree) == "" {
		t.Skip("run by a test that kills it")
	}
	f := pyFixture{hopspace: os.Getenv(childHopspace)}
	_ = f.manager(t, nil, nil).EnsureDeps(os.Getenv(childWorktree), "one")
}

func TestInstallLock_KilledRunHoldsNothing(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldsInstall$")
	cmd.Env = append(os.Environ(), childHopspace+"="+f.hopspace, childWorktree+"="+wt, "FAKE_NPM_KILL=1")
	out, err := cmd.CombinedOutput()
	require.ErrorContains(t, err, "killed", "the child must die mid-install: %s", out)
	assert.Len(t, f.records(t), 1, "the install stays marked unfinished")

	next := f.ensure(t, wt)

	assert.Zero(t, next.Busy())
	assert.Equal(t, 2, f.installs(t, wt))
	assertLinked(t, wt)
	assert.Empty(t, f.records(t))
}

func TestInstallLock_RecordsDirectoryStays(t *testing.T) {
	f := newLockFixture(t)
	f.ensure(t, f.node(t, "one"))

	// Removing it once empty raced another run writing a record into it.
	assert.Empty(t, f.records(t))
}

func TestInstallLock_DroppingRecordsSparesARunningInstall(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	first := f.block(t, wt)

	services.DropInstallRecords(afero.NewOsFs(), f.hopspace, wt)
	assert.Len(t, f.records(t), 1)

	require.NoError(t, first.finish())
}

// emptied installs for a worktree, then empties the install through it, so
// the next run installs again into a store entry the registry knows.
func (f lockFixture) emptied(t *testing.T) (wt, install string) {
	t.Helper()
	wt = f.node(t, "one")
	f.ensure(t, wt)
	found, err := filepath.Glob(filepath.Join(services.DepsStorePath(f.hopspace), "*", "node_modules"))
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.NoError(t, os.RemoveAll(filepath.Join(found[0], "a")))
	return wt, found[0]
}

func TestInstallLock_GCKeepsAnInstallBeingMade(t *testing.T) {
	f := newLockFixture(t)
	wt, install := f.emptied(t)
	first := f.block(t, wt)
	worktrees := map[string]string{"one": wt}

	for _, dryRun := range []bool{true, false} {
		dm := f.manager(t, nil, nil)
		removed, _, err := dm.GarbageCollect(worktrees, dryRun)
		require.NoError(t, err)
		assert.Empty(t, removed)
		assert.Len(t, dm.Kept(), 1)
		assert.DirExists(t, install)
	}

	require.NoError(t, first.finish())
	assertLinked(t, wt)
}

func TestInstallLock_GCSeesALinkMadeSinceTheListing(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	f.ensure(t, wt)

	dm := f.manager(t, nil, nil)
	dm.SetWorktreeLister(func() map[string]string { return map[string]string{"one": wt} })
	removed, _, err := dm.GarbageCollect(map[string]string{}, false)
	require.NoError(t, err)
	assert.Empty(t, removed)
	assertLinked(t, wt)

	// With no worktree linking it, it goes.
	removed, _, err = f.manager(t, nil, nil).GarbageCollect(map[string]string{}, false)
	require.NoError(t, err)
	assert.Len(t, removed, 1)
}

func TestInstallLock_InstallWaitsForGC(t *testing.T) {
	f := newLockFixture(t)
	wt := f.node(t, "one")
	unlock, err := f.manager(t, nil, nil).LockStoreForTest()
	require.NoError(t, err)

	during := f.ensure(t, wt)
	assert.Equal(t, 1, during.Busy())
	assert.Zero(t, f.installs(t, wt))

	unlock()
	assert.Zero(t, f.ensure(t, wt).Busy())
	assertLinked(t, wt)
}
