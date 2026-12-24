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

// Pruning a hub's hop.json entry drops what the shared hopspace holds for
// that worktree, never its volume data, and keeps the entries that are the
// only record of where data is.
func TestPruneHubBranch_DropsItsHopspaceRecords(t *testing.T) {
	for name, c := range map[string]struct {
		dryRun, elsewhere bool
	}{
		"prune":                       {},
		"dry run":                     {dryRun: true},
		"data recorded only in entry": {elsewhere: true},
	} {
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
			key, volumes := w.env("g1", "g1", "gone")
			other, _ := w.env("g2", "g2", "gone")
			if c.elsewhere {
				volumes = filepath.Join(w.hopspace, "legacy", "gone")
				require.NoError(t, os.MkdirAll(volumes, 0o755))
				w.write(filepath.Join(volumes, "data"), "v")
				cfg, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
				require.NoError(t, err)
				cfg.Branches[key] = config.BranchVolumes{Volumes: map[string]string{"db": volumes}}
				require.NoError(t, config.NewWriter(w.fs).WriteVolumesConfig(w.hopspace, cfg))
			}
			require.NoError(t, os.RemoveAll(key))
			st, err := state.LoadState(w.fs)
			require.NoError(t, err)

			var recs []pruneRecord
			captureRemoveOutput(t, func() { recs = pruneOrphanedHubBranches(w.fs, git.New(), st, c.dryRun) })

			var kinds []string
			for _, r := range recs {
				kinds = append(kinds, r.Kind)
			}
			want := []string{pruneKindHopJSONEntry, pruneKindHopspaceRecord, pruneKindPortsEntry, pruneKindVolumesEntry}
			if c.elsewhere {
				want = want[:2]
			}
			assert.Equal(t, want, kinds)

			hs, err := hop.LoadHopspace(w.fs, w.hopspace)
			require.NoError(t, err)
			ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
			require.NoError(t, err)
			vols, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
			require.NoError(t, err)
			_, recorded := hs.Config.Branches[key]
			assert.Equal(t, c.dryRun, recorded, "hopspace record")
			assert.Equal(t, c.dryRun || c.elsewhere, has(ports.Branches, key), "ports entry")
			assert.Equal(t, c.dryRun || c.elsewhere, has(vols.Branches, key), "volumes entry")
			assert.True(t, has(ports.Branches, other) && has(vols.Branches, other), "another hub's entries")
			assert.FileExists(t, filepath.Join(volumes, "data"))
		})
	}
}

func has[V any](m map[string]V, key string) bool {
	_, ok := m[key]
	return ok
}
