package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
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
// The wait for that run is the real one.
func TestFixDependencies_BusyRepairIsNotCountedAsFixed(t *testing.T) {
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

	assert.NoError(t, doctorResult(*r))
	assert.Zero(t, r.fixed)
	assert.Len(t, r.records, 1)
	assert.NoDirExists(t, filepath.Join(wt, "mdeps"))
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
