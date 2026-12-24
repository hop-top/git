package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

func sorted(s []string) []string {
	slices.Sort(s)
	return s
}

// env records ports, volumes and volume data for the worktree of branch of
// the hub spelled via, whose directory is dir.
func (w *diskWorld) env(via, dir, branch string) (key, volumes string) {
	t := w.t
	key = w.path(via + "/hops/" + branch)
	ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
	if err != nil {
		ports = &config.PortsConfig{Branches: map[string]config.BranchPorts{}}
	}
	ports.Branches[key] = config.BranchPorts{Hub: w.path(via), Branch: branch, Worktree: key}
	require.NoError(t, config.NewWriter(w.fs).WritePortsConfig(w.hopspace, ports))
	vols, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
	if err != nil {
		vols = &config.VolumesConfig{Branches: map[string]config.BranchVolumes{}}
	}
	vols.Branches[key] = config.BranchVolumes{Volumes: map[string]string{"db": "v"}}
	require.NoError(t, config.NewWriter(w.fs).WriteVolumesConfig(w.hopspace, vols))
	volumes = filepath.Join(w.hopspace, "volumes", services.HubKey(w.path(dir)), "db")
	require.NoError(t, os.MkdirAll(volumes, 0o755))
	w.write(filepath.Join(volumes, "data"), "v")
	return key, volumes
}

func (w *diskWorld) relink(target, name string) {
	require.NoError(w.t, os.Remove(w.path(name)))
	w.link(target, name)
}

// A link that now leads to another hub: what was recorded under it for
// worktrees that are not that hub's stays, and keeps the hopspace.
func TestRemoveHub_RepointedLink(t *testing.T) {
	for name, branch := range map[string]string{"a branch of its own": "two", "the same branch": "main"} {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			w.hubs("g1", "g2")
			w.inState("g1", "l")
			w.records("g1")
			_, ownVolumes := w.env("g1", "g1", "main")

			// g2, used through l, recorded only so.
			w.link("g2", "l")
			w.add("l", branch)
			theirs, theirVolumes := w.env("l", "g2", branch)
			w.relink("g1", "l")
			// And a worktree of g1 added through l.
			hub, err := hop.LoadHub(w.fs, w.path("g1"))
			require.NoError(t, err)
			require.NoError(t, hub.Update(func(cfg *config.HubConfig) error {
				cfg.Branches["own"] = config.HubBranch{Path: w.path("l/hops/own"), HopspaceBranch: "own"}
				return nil
			}))
			w.add("l", "own")

			rec, out := w.removeAsPreviewed("g1")

			assert.False(t, rec.Removed, out)
			assert.Contains(t, rec.Reason, "recorded under "+w.path("l"))
			hs, err := hop.LoadHopspace(w.fs, w.hopspace)
			require.NoError(t, err)
			assert.Len(t, hs.Config.Branches, 1, out)
			assert.Contains(t, hs.Config.Branches, theirs)
			ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
			require.NoError(t, err)
			assert.Len(t, ports.Branches, 1)
			assert.Contains(t, ports.Branches, theirs)
			vols, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
			require.NoError(t, err)
			assert.Len(t, vols.Branches, 1)
			assert.Contains(t, vols.Branches, theirs)
			assert.FileExists(t, filepath.Join(theirVolumes, "data"))
			assert.FileExists(t, filepath.Join(ownVolumes, "data"))

			st, err := state.LoadState(w.fs)
			require.NoError(t, err)
			repo := st.Repositories["github.com/test/repo"]
			require.NotNil(t, repo)
			require.Len(t, repo.Worktrees, 1)
			assert.Contains(t, repo.Worktrees, theirs)
			var hubs []string
			for _, h := range repo.Hubs {
				hubs = append(hubs, h.Path)
			}
			assert.Equal(t, []string{w.path("l")}, hubs)
		})
	}
}

// Removing through a repointed link takes what it records of the hub it
// leads to, which stays, and leaves the rest.
func TestRemoveHub_ThroughARepointedLink(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("g1", "g2")
	w.inState("g1", "l")
	w.records("g1")
	w.link("g2", "l")
	w.add("l", "two")
	w.relink("g1", "l")

	rec, out := w.removeAsPreviewed("l")

	assert.False(t, rec.Removed, out)
	assert.Contains(t, out, "the worktrees of hub "+w.path("l")+" from state")
	assert.Equal(t, []string{w.path("g1"), w.path("l")}, sorted(w.recordHubs()), out)
	st, err := state.LoadState(w.fs)
	require.NoError(t, err)
	repo := st.Repositories["github.com/test/repo"]
	require.NotNil(t, repo)
	assert.Len(t, repo.Worktrees, 1)
	assert.Len(t, repo.Hubs, 2)
}

// The target of remove is a link to a hub that was moved there: nothing
// records where it is now, and it stays.
func TestRemoveHub_MovedBehindALink(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("old")
	w.inState("old")
	w.records("old")
	require.NoError(t, os.Rename(w.path("old"), w.path("new")))
	w.link("new", "old")

	rec, out := w.removeAsPreviewed("old")

	assert.False(t, rec.Removed, out)
	assert.Equal(t, "still used by "+w.path("new"), rec.Reason)
	exists, _ := afero.Exists(w.fs, w.path("new/hop.json"))
	assert.True(t, exists)
}

// A worktree the hub lists is its own wherever it is: recorded under a link
// to the hub, it goes with it.
func TestRemoveHub_ListedWorktreeOutsideTheHub(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("g1")
	w.inState("g1")
	w.records("g1")
	w.link("g1", "l")
	wt := w.path("else")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	hub, err := hop.LoadHub(w.fs, w.path("g1"))
	require.NoError(t, err)
	require.NoError(t, hub.Update(func(cfg *config.HubConfig) error {
		cfg.Branches["out"] = config.HubBranch{Path: wt, HopspaceBranch: "out"}
		return nil
	}))
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(t, err)
	require.NoError(t, hs.RegisterBranch(w.path("l"), "out", wt))

	rec, out := w.removeAsPreviewed("g1")

	assert.True(t, rec.Removed, out)
}
