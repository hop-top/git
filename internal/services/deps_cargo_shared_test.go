package services_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/services"
)

// v0.1.0-alpha.1 could link target/ into the store (doctor --fix over the
// empty directory an interrupted fetch left), so worktrees build into one
// shared folder. doctor reports it; --fix removes the link only.
func TestDepsCargo_TargetLinkedIntoStore(t *testing.T) {
	for name, store := range map[string]func(hopspace, dataHome string) string{
		"data home, old layout": func(_, dataHome string) string {
			return filepath.Join(dataHome, "org", "repo", "deps", "target.083791")
		},
		"hopspace, current layout": func(hopspace, _ string) string {
			return filepath.Join(services.DepsStorePath(hopspace), "083791", "target")
		},
	} {
		t.Run(name, func(t *testing.T) {
			hopspace := setupDepsTestDir(t)
			shared := store(hopspace, os.Getenv("GIT_HOP_DATA_HOME"))
			require.NoError(t, os.MkdirAll(shared, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(shared, "app"), []byte("x"), 0o644))
			dm := newStoreManager(t, hopspace, cargoPM("true"))
			wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
			link := filepath.Join(wt, "target")
			require.NoError(t, os.Symlink(shared, link))
			worktrees := map[string]string{"main": wt}

			issues, err := dm.Audit(worktrees)
			require.NoError(t, err)
			require.Len(t, issues, 1)
			assert.Equal(t, services.IssueSharedBuildDir, issues[0].Type)
			assert.Equal(t, services.SeverityError, issues[0].Type.Severity())

			require.NoError(t, dm.Fix(issues, false))

			_, err = os.Lstat(link)
			assert.True(t, os.IsNotExist(err), "link removed: %v", err)
			assert.FileExists(t, filepath.Join(shared, "app"), "the store folder stays")
		})
	}
}

// A link of the user's own is not ours to report.
func TestDepsCargo_OwnTargetLinkAccepted(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	dm := newStoreManager(t, hopspace, cargoPM("true"))
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(wt, "target")))

	issues, err := dm.Audit(map[string]string{"main": wt})
	require.NoError(t, err)
	assert.Empty(t, issues)
}

// A directory that took the link's place since the audit is kept.
func TestDepsCargo_FixSharedLeavesADirectory(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	pm := cargoPM("true")
	dm := newStoreManager(t, hopspace, pm)
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
	built := buildOutput(t, wt)

	require.NoError(t, dm.Fix([]services.Issue{{Type: services.IssueSharedBuildDir, WorktreePath: wt, Branch: "main", PM: pm}}, false))

	assert.FileExists(t, built)
}
