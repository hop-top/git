package cmd

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/services"
)

// An install another run is still making is not one --dry-run would repair,
// nor an error left behind.
func TestFixDependencies_DryRunLeavesARunningInstall(t *testing.T) {
	r := &doctorReport{}
	r.record(doctorKindWarning, doctorCheckDependencies, "one", "another git-hop run is installing node_modules")

	fixDependencies(nil, []services.Issue{{Type: services.IssueInstalling, Branch: "one"}}, 0,
		doctorOpts{fix: true, dryRun: true}, r)

	assert.NoError(t, doctorResult(*r))
	assert.Len(t, r.records, 1)
}

// A repair left to another run is neither counted as made nor as failed.
func TestFixDependencies_BusyRepairIsNotCountedAsFixed(t *testing.T) {
	shortWait(t)
	hopspace := t.TempDir()
	wt := filepath.Join(hopspace, "hops", "one")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "m.lock"), []byte("m\n"), 0o644))
	pm := services.PackageManager{
		Name: "m", DetectFiles: []string{"m.lock"}, LockFiles: []string{"m.lock"},
		DepsDir: "mdeps", InstallCmd: []string{"sh", "-c", "mkdir -p mdeps/a"},
	}
	fs := afero.NewOsFs()
	registry, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, hopspace, registry, []services.PackageManager{pm}, nil)
	busy := filelock.New(filepath.Join(services.DepsStorePath(hopspace), ".locks", "store.lock"))
	held, err := busy.TryAcquire()
	require.NoError(t, err)
	require.True(t, held)
	defer func() { _ = busy.Release() }()
	r := &doctorReport{}
	r.record(doctorKindWarning, doctorCheckDependencies, "one", "another git-hop run is installing mdeps")

	issue := services.Issue{Type: services.IssueInstalling, Branch: "one", WorktreePath: wt, PM: pm, ExpectedHash: "abc123"}
	fixDependencies(dm, []services.Issue{issue}, 0, doctorOpts{fix: true}, r)

	assert.NoError(t, doctorResult(*r), "a warning's repair left for later is not a failure")
	assert.Equal(t, 1, r.blockedTotal())
	assert.Zero(t, r.fixed)
	assert.Len(t, r.records, 1)
	assert.NoDirExists(t, filepath.Join(wt, "mdeps"))
}

// holdTarget holds the lock of an install into wt/dir, as another run does.
func holdTarget(t *testing.T, hopspace, wt, dir string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(wt)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte(filepath.Join(resolved, dir)))
	hold(t, filepath.Join(services.DepsStorePath(hopspace), ".locks", fmt.Sprintf("%x.lock", sum[:8])))
}

func hold(t *testing.T, path string) {
	t.Helper()
	lock := filelock.New(path)
	held, err := lock.TryAcquire()
	require.NoError(t, err)
	require.True(t, held)
	t.Cleanup(func() { _ = lock.Release() })
}

// A broken install left to another run stays broken: the run fails, even
// though the same branch had another repair land.
func TestFixDependencies_BrokenInstallLeftBusyFails(t *testing.T) {
	shortWait(t)
	hopspace := t.TempDir()
	wt := filepath.Join(hopspace, "hops", "one")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	var pms []services.PackageManager
	var issues []services.Issue
	r := &doctorReport{}
	for _, name := range []string{"m", "n"} {
		require.NoError(t, os.WriteFile(filepath.Join(wt, name+".lock"), []byte(name), 0o644))
		pm := services.PackageManager{
			Name: name, DetectFiles: []string{name + ".lock"}, LockFiles: []string{name + ".lock"},
			DepsDir: name + "deps", InstallCmd: []string{"sh", "-c", "mkdir -p " + name + "deps/a"},
		}
		pms = append(pms, pm)
		issues = append(issues, services.Issue{Type: services.IssueMissingDeps, Branch: "one", WorktreePath: wt, PM: pm, ExpectedHash: "abc123"})
		r.fixableIssue(doctorCheckDependencies, "one", "missing %s", pm.DepsDir)
	}
	fs := afero.NewOsFs()
	registry, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, hopspace, registry, pms, nil)
	holdTarget(t, hopspace, wt, "mdeps")

	fixDependencies(dm, issues, 0, doctorOpts{fix: true}, r)

	assert.Error(t, doctorResult(*r))
	assert.Equal(t, 1, r.blockedTotal())
	assert.Equal(t, 1, r.fixed)
	var failed []string
	for _, rec := range r.records {
		if rec.Kind == doctorKindFailed {
			failed = append(failed, rec.Message)
		}
	}
	assert.Equal(t, []string{"repair mdeps: gave up waiting for another git-hop run installing into " + filepath.Join(wt, "mdeps")}, failed)
}

// doctor counts what a running install kept it from checking, once, and its
// last line says so instead of calling the installation healthy.
func TestDoctor_RunningInstallIsNotHealthy(t *testing.T) {
	shortWait(t)
	for name, opts := range map[string]doctorOpts{"plain": {}, "dry run": {fix: true, dryRun: true}, "fix": {fix: true}} {
		t.Run(name, func(t *testing.T) {
			hub := t.TempDir()
			wt := filepath.Join(hub, "hops", "one")
			require.NoError(t, os.MkdirAll(wt, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(hub, "hop.json"),
				[]byte(`{"repo":{"org":"o","repo":"r"},"branches":{"one":{"path":"hops/one"}}}`), 0o644))
			for _, file := range []string{"package.json", "package-lock.json"} {
				require.NoError(t, os.WriteFile(filepath.Join(wt, file), []byte("{}\n"), 0o644))
			}
			holdTarget(t, hub, wt, "node_modules")
			r := &doctorReport{}

			out := captureStdout(t, func() {
				checkDependencies(afero.NewOsFs(), hub, opts, r)
				summarizeDoctor(opts, *r)
			})

			assert.Equal(t, 1, r.blockedTotal())
			assert.NoError(t, doctorResult(*r))
			assert.NotContains(t, out, "healthy")
			lines := strings.Split(strings.TrimSpace(out), "\n")
			assert.Contains(t, lines[len(lines)-1], "1 dependency folder(s) not checked or repaired: an install is running")
		})
	}
}

func TestSummarizeDoctor_RunningInstallIsTheLastLine(t *testing.T) {
	r := doctorReport{blocked: map[services.LockCause]int{services.CauseInstalling: 1}}
	r.fixableIssue(doctorCheckDependencies, "one", "missing mdeps")

	out := captureStdout(t, func() { summarizeDoctor(doctorOpts{}, r) })

	lines := strings.Split(strings.TrimSpace(out), "\n")
	assert.Contains(t, lines[len(lines)-1], "an install is running")
}

// env gc's result names what it kept, whether a run holds the install or
// the whole store.
func TestRemoveOrphanedDeps_ReportsWhatItKept(t *testing.T) {
	shortWait(t)
	for name, lock := range map[string]func(key string) string{
		"install in use": func(key string) string {
			sum := sha256.Sum256([]byte(key))
			return fmt.Sprintf("%x.other.use", sum[:8])
		},
		"store busy": func(string) string { return "store.lock" },
	} {
		t.Run(name, func(t *testing.T) {
			hopspace := t.TempDir()
			const key = "abc123/node_modules"
			install := filepath.Join(services.DepsStorePath(hopspace), filepath.FromSlash(key))
			require.NoError(t, os.MkdirAll(install, 0o755))
			fs := afero.NewOsFs()
			registry := &services.DepsRegistry{Entries: map[string]services.DepsEntry{key: {}}}
			dm := services.NewDepsManagerFromParts(fs, hopspace, registry, nil, nil)
			hold(t, filepath.Join(services.DepsStorePath(hopspace), ".locks", lock(key)))
			preview := []envGCRecord{{Action: "would-delete", Key: key, Path: install}}

			records, size, err := removeOrphanedDeps(fs, dm, map[string]string{}, preview, hopspace, []string{key})

			require.NoError(t, err)
			assert.Zero(t, size)
			require.Len(t, records, 1)
			assert.Equal(t, "kept", records[0].Action)
			assert.Equal(t, key, records[0].Key)
			assert.DirExists(t, install)
		})
	}
}

// env gc looks for links in worktrees git has that hop.json does not record
// yet: git hop add records one only after installing its dependencies.
func TestGCWorktrees_ListsUnrecordedWorktrees(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hub, added := filepath.Join(root, "hub"), filepath.Join(root, "added")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", hub},
		{"-C", hub, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", hub, "worktree", "add", "-q", "-b", "added", added},
	} {
		out, err := exec.Command("git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	require.NoError(t, os.WriteFile(filepath.Join(hub, "hop.json"), []byte(`{"repo":{},"branches":{}}`), 0o644))

	assert.Contains(t, gcWorktrees(afero.NewOsFs(), hub), added)
}

func (r doctorReport) blockedTotal() (n int) {
	for _, c := range r.blocked {
		n += c
	}
	return n
}

// shortWait has a run that finds a lock held give up at once.
func shortWait(t *testing.T) {
	t.Helper()
	prev := services.InstallWait
	services.InstallWait = 0
	t.Cleanup(func() { services.InstallWait = prev })
}

func oneNodeHub(t *testing.T) (hub, wt string) {
	t.Helper()
	hub = t.TempDir()
	wt = filepath.Join(hub, "hops", "one")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hub, "hop.json"),
		[]byte(`{"repo":{"org":"o","repo":"r"},"branches":{"one":{"path":"hops/one"}}}`), 0o644))
	for _, file := range []string{"package.json", "package-lock.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(wt, file), []byte("{}\n"), 0o644))
	}
	return hub, wt
}

// A lock this user may not open is not an install running: doctor says it
// cannot check, and --fix, and its preview, fail.
func TestDoctor_UncheckableLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any file")
	}
	for name, opts := range map[string]doctorOpts{"plain": {}, "dry run": {fix: true, dryRun: true}, "fix": {fix: true}} {
		t.Run(name, func(t *testing.T) {
			hub, wt := oneNodeHub(t)
			resolved, err := filepath.EvalSymlinks(wt)
			require.NoError(t, err)
			sum := sha256.Sum256([]byte(filepath.Join(resolved, "node_modules")))
			locks := filepath.Join(services.DepsStorePath(hub), ".locks")
			require.NoError(t, os.MkdirAll(locks, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(locks, fmt.Sprintf("%x.lock", sum[:8])), nil, 0o444))
			r := &doctorReport{}

			out := captureStdout(t, func() {
				checkDependencies(afero.NewOsFs(), hub, opts, r)
				summarizeDoctor(opts, *r)
			})

			assert.Equal(t, 1, r.blockedTotal())
			assert.NotContains(t, out, "healthy")
			assert.NotContains(t, out, "is running")
			lines := strings.Split(strings.TrimSpace(out), "\n")
			assert.Contains(t, lines[len(lines)-1], "a lock cannot be checked")
			if opts.fix {
				assert.Error(t, doctorResult(*r))
			} else {
				assert.NoError(t, doctorResult(*r))
			}
		})
	}
}

// env gc holding the store is named as what it is.
func TestDoctor_StoreHeldByGCIsNotAnInstall(t *testing.T) {
	shortWait(t)
	hub, _ := oneNodeHub(t)
	hold(t, filepath.Join(services.DepsStorePath(hub), ".locks", "store.lock"))
	opts := doctorOpts{fix: true}
	r := &doctorReport{}

	out := captureStdout(t, func() {
		checkDependencies(afero.NewOsFs(), hub, opts, r)
		summarizeDoctor(opts, *r)
	})

	lines := strings.Split(strings.TrimSpace(out), "\n")
	assert.Contains(t, lines[len(lines)-1], "git hop env gc is running")
	assert.NotContains(t, out, "an install is running")
	assert.Error(t, doctorResult(*r), "the missing dependencies are still missing")
}

// A repair another run made before --fix got there is resolved, not fixed.
func TestFixDependencies_SettledIsNotCountedAsFixed(t *testing.T) {
	hopspace := t.TempDir()
	wt := filepath.Join(hopspace, "hops", "one")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "m.lock"), []byte("m\n"), 0o644))
	pm := services.PackageManager{
		Name: "m", DetectFiles: []string{"m.lock"}, LockFiles: []string{"m.lock"},
		DepsDir: "mdeps", InstallCmd: []string{"sh", "-c", "mkdir -p mdeps/a"},
	}
	fs := afero.NewOsFs()
	registry, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, hopspace, registry, []services.PackageManager{pm}, nil)
	issues, err := dm.Audit(map[string]string{"one": wt})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.NoError(t, dm.EnsureDeps(wt, "one"), "another run sets it up")
	r := &doctorReport{}
	r.fixableIssue(doctorCheckDependencies, "one", "missing mdeps")

	fixDependencies(dm, issues, 0, doctorOpts{fix: true}, r)

	assert.Zero(t, r.fixed)
	assert.Len(t, r.records, 1)
	assert.NoError(t, doctorResult(*r))
}
