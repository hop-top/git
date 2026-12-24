package services_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/services"
)

// Cargo's target/ is build output of one worktree, not an install: cargo
// fetch fills Cargo's own cache and never writes it. The deps layer must
// run the fetch and leave target/ alone.

// cargoPM is the built-in cargo entry with its command replaced.
func cargoPM(script string) services.PackageManager {
	return services.PackageManager{
		Name:        "cargo",
		DetectFiles: []string{"Cargo.toml"},
		LockFiles:   []string{"Cargo.lock"},
		DepsDir:     "target",
		InstallCmd:  []string{"sh", "-c", script},
	}
}

func newCargoWorktree(t *testing.T, dir string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Cargo.lock"), []byte("version = 4\n"), 0o644))
	return dir
}

func buildOutput(t *testing.T, wt string) string {
	t.Helper()
	built := filepath.Join(wt, "target", "debug", "app")
	require.NoError(t, os.MkdirAll(filepath.Dir(built), 0o755))
	require.NoError(t, os.WriteFile(built, []byte("binary"), 0o755))
	return built
}

func TestDepsCargo_EnsureDepsKeepsTarget(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	log := filepath.Join(t.TempDir(), "install.log")
	dm := newStoreManager(t, hopspace, cargoPM("echo install >> '"+log+"'"))
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
	built := buildOutput(t, wt)

	assert.NoError(t, dm.EnsureDeps(wt, "main"))

	assert.Equal(t, 1, installCount(t, log), "the fetch still runs")
	assert.FileExists(t, built)
	assert.Empty(t, dm.Registry.Entries)
	hash, err := (&services.PackageManager{}).HashLockfile(afero.NewOsFs(), filepath.Join(wt, "Cargo.lock"))
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(services.DepsStorePath(hopspace), hash), "nothing in the store")
}

// A fetch that fails is a warm-up lost, not a failed set-up: the package
// managers after cargo still run.
func TestDepsCargo_FailedFetchIsNotAnError(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	dm := newStoreManager(t, hopspace, cargoPM("exit 1"))
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))

	require.NoError(t, dm.EnsureDeps(wt, "main"))
	assert.NoDirExists(t, filepath.Join(wt, "target"))
}

func TestDepsCargo_AuditAcceptsAnyTarget(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	dm := newStoreManager(t, hopspace, cargoPM("true"))
	built := newCargoWorktree(t, filepath.Join(hopspace, "hops", "built"))
	buildOutput(t, built)
	unbuilt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "unbuilt"))

	issues, err := dm.Audit(map[string]string{"built": built, "unbuilt": unbuilt})
	require.NoError(t, err)
	assert.Empty(t, issues)
}

// An issue list from elsewhere must not get target/ moved either.
func TestDepsCargo_FixKeepsTarget(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	log := filepath.Join(t.TempDir(), "install.log")
	pm := cargoPM("echo install >> '" + log + "'")
	dm := newStoreManager(t, hopspace, pm)
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
	built := buildOutput(t, wt)

	assert.NoError(t, dm.Fix([]services.Issue{{
		Type: services.IssueLocalFolder, WorktreePath: wt, Branch: "main", PM: pm, ExpectedHash: "abc123",
	}}, false))

	assert.FileExists(t, built)
}

// The rule is the built-in layout's alone: a cargo entry pointed at another
// directory is shared through the store as configured.
func TestDepsCargo_CustomDepsDirStillShared(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	pm := cargoPM("mkdir -p vendor && echo ok > vendor/dep")
	pm.DepsDir = "vendor"
	dm := newStoreManager(t, hopspace, pm)
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))

	require.NoError(t, dm.EnsureDeps(wt, "main"))
	assert.Len(t, dm.Registry.Entries, 1)
}
