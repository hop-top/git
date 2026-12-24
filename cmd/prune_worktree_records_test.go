package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// Pruning a hub's hop.json entry drops the shared hopspace's record of that
// worktree, and nothing that says which ports and data are the worktree's.
func TestPruneHubBranch_DropsItsHopspaceRecord(t *testing.T) {
	for name, dryRun := range map[string]bool{"prune": false, "dry run": true} {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			w.hubs("g1", "g2")
			w.inState("g1", "g2")
			w.records("g1", "g2")
			hub, err := hop.LoadHub(w.fs, w.path("g1"))
			require.NoError(t, err)
			require.NoError(t, hub.Update(func(cfg *config.HubConfig) error {
				cfg.Branches["gone"] = config.HubBranch{Path: "hops/gone", HopspaceBranch: "gone"}
				return nil
			}))
			w.add("g1", "gone")
			w.add("g2", "gone")
			key, volumes := w.env("g1", "g1", "gone")
			require.NoError(t, os.RemoveAll(key))
			st, err := state.LoadState(w.fs)
			require.NoError(t, err)

			var recs []pruneRecord
			captureRemoveOutput(t, func() { recs = pruneOrphanedHubBranches(w.fs, git.New(), st, dryRun) })

			var kinds []string
			for _, r := range recs {
				kinds = append(kinds, r.Kind)
			}
			assert.Equal(t, []string{pruneKindHopJSONEntry, pruneKindHopspaceRecord}, kinds)
			assert.Equal(t, dryRun, w.recorded(key), "hopspace record")
			assert.True(t, w.recorded(w.path("g2/hops/gone")), "the same branch of another hub")
			ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
			require.NoError(t, err)
			assert.Contains(t, ports.Branches, key)
			vols, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
			require.NoError(t, err)
			assert.Contains(t, vols.Branches, key)
			assert.FileExists(t, filepath.Join(volumes, "data"))
		})
	}
}

// Of what git still lists for the branch, only another directory that is
// there keeps the record.
func TestPruneWorktreeRecord_WorktreeGitMoved(t *testing.T) {
	for name, c := range map[string]struct {
		listed, branch string
		make, kept     bool
	}{
		"moved":              {listed: "elsewhere", branch: "gone", make: true, kept: true},
		"moved, gone since":  {listed: "elsewhere", branch: "gone"},
		"at the old path":    {listed: "g1/hops/gone", branch: "gone"},
		"of another branch":  {listed: "elsewhere", branch: "other", make: true},
		"listed by no entry": {},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			w.hubs("g1")
			w.records("g1")
			w.add("g1", "gone")
			key := w.path("g1/hops/gone")
			require.NoError(t, os.RemoveAll(key))
			registry := ""
			if c.listed != "" {
				registry = "worktree " + w.path(c.listed) + "\nHEAD 0\nbranch refs/heads/" + c.branch + "\n\n"
			}
			if c.make {
				require.NoError(t, os.MkdirAll(w.path(c.listed), 0o755))
				w.write(filepath.Join(w.path(c.listed), ".git"), "gitdir: x\n")
			}
			hub, err := hop.LoadHub(w.fs, w.path("g1"))
			require.NoError(t, err)

			captureRemoveOutput(t, func() {
				pruneWorktreeRecord(w.fs, "github.com/test/repo", hub, w.path("g1"), "gone", key, registry, false)
			})

			assert.Equal(t, c.kept, w.recorded(key))
		})
	}
}

// recorded reports whether the hopspace records the worktree under key.
func (w *diskWorld) recorded(key string) bool {
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(w.t, err)
	_, ok := hs.Config.Branches[key]
	return ok
}
