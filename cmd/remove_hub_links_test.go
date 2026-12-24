package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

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

// Two links that now lead to the removed hub both record its worktree's
// directory: one of them may have led to the other hub then.
func TestRemoveHub_TwoLinksToOneDirectory(t *testing.T) {
	w := newDiskWorld(t)
	require.NoError(t, os.MkdirAll(w.path("dirA"), 0o755))
	require.NoError(t, os.MkdirAll(w.path("dirB"), 0o755))
	w.link("dirA", "la")
	w.link("dirB", "cur")
	w.hubs("dirA/app", "dirB/app")
	w.inState("la/app", "cur/app")
	w.records("la/app", "cur/app")
	w.relink("dirA", "cur")

	rec, out := w.removeAsPreviewed("dirA/app")

	assert.False(t, rec.Removed, out)
	assert.ElementsMatch(t, []string{w.path("la/app"), w.path("cur/app")}, w.recordHubs(), out)
}

// A hub nested in the removed one goes with it: the run and the preview
// give what was settled while it was there.
func TestRemoveHub_NestedHub(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("a", "a/nested")
	w.inState("a", "a/nested")
	w.records("a", "a/nested")

	rec, out := w.removeAsPreviewed("a")

	assert.False(t, rec.Removed, out)
	assert.Equal(t, "still used by "+w.path("a/nested"), rec.Reason)
}

// The hint names nothing to be run in a hub that goes with the removed one.
func TestRemoveHub_NestedHubHint(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("a", "a/nested")
	w.inState("a", "a/nested", "gone")
	w.records("a", "a/nested", "gone")

	_, out := w.removeAsPreviewed("a")

	assert.Contains(t, out, "'git hop prune --all' forgets it")
}

// A ports.json entry naming the hub and no worktree is the hub's own.
func TestRemoveHub_EntryNamingNoWorktree(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("real/g1", "g2")
	w.link("real", "lk")
	w.inState("lk/g1", "g2")
	w.records("lk/g1", "g2")
	require.NoError(t, config.NewWriter(w.fs).WritePortsConfig(w.hopspace, &config.PortsConfig{
		Branches: map[string]config.BranchPorts{"old": {Hub: w.path("lk/g1"), Branch: "old"}},
	}))

	rec, out := w.removeAsPreviewed("lk/g1")

	assert.Equal(t, "still used by "+w.path("g2"), rec.Reason, out)
	ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
	require.NoError(t, err)
	assert.Empty(t, ports.Branches)
}

// Only a path that does not go through a link says a missing worktree is
// nobody else's.
func TestRemoveHub_MissingWorktreeUnderALinkedParent(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("real/g1")
	w.link("real", "lk")
	w.inState("lk/g1")
	w.records("lk/g1")
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(t, err)
	require.NoError(t, hs.RegisterBranch(w.path("lk/g1"), "out", w.path("outside/out")))

	rec, out := w.removeAsPreviewed("lk/g1")

	assert.True(t, rec.Removed, out)
}

// The ports entry prune leaves of a gone worktree is no sign of another hub,
// though its path goes through a link.
func TestRemoveHub_PortsEntryOfAGoneWorktree(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("real/g1")
	w.link("real", "lk")
	w.inState("lk/g1")
	w.records("lk/g1")
	w.env("lk/g1", "real/g1", "gone")
	require.NoError(t, os.RemoveAll(filepath.Join(w.hopspace, "volumes")))

	rec, out := w.removeAsPreviewed("lk/g1")

	assert.True(t, rec.Removed, out)
}

// Beside a hub that keeps the hopspace, that entry goes with the removed
// hub: nothing would drop it later.
func TestRemoveHub_PortsEntryOfAGoneWorktreeGoes(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("real/g1", "real/g2")
	w.link("real", "lk")
	w.inState("lk/g1", "lk/g2")
	w.records("lk/g1", "lk/g2")
	w.env("lk/g1", "real/g1", "gone")
	theirs, _ := w.env("lk/g2", "real/g2", "gone")

	rec, out := w.removeAsPreviewed("lk/g1")

	assert.Equal(t, "still used by "+w.path("lk/g2"), rec.Reason, out)
	ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
	require.NoError(t, err)
	assert.Len(t, ports.Branches, 1)
	assert.Contains(t, ports.Branches, theirs)
	vols, err := config.NewLoader(w.fs).LoadVolumesConfig(w.hopspace)
	require.NoError(t, err)
	assert.Len(t, vols.Branches, 1)
	assert.Contains(t, vols.Branches, theirs)
}

// What the command removes for a target: never a symlink, never a
// directory other than the one the path leads to.
func TestHubTarget(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("app", "far/app")
	require.NoError(t, os.MkdirAll(w.path("far/sub"), 0o755))
	w.link("far/sub", "l")
	w.link("app", "link")

	for _, target := range []string{"app", "./app/", w.path("app") + "/.", w.path("far/sub") + "/../app"} {
		got, err := hubTarget(w.fs, w.root, target)
		require.NoError(t, err, target)
		assert.True(t, got == w.path("app") || got == w.path("far/app"), "%s: %s", target, got)
	}
	for _, target := range []string{"link", "link/", "./link/.", w.path("link") + "/./"} {
		_, err := hubTarget(w.fs, w.root, target)
		require.Error(t, err, target)
		assert.Contains(t, err.Error(), "is a symlink to the hub "+w.path("app"), target)
	}
	for _, target := range []string{"l/../app", w.path("l") + "/../app"} {
		_, err := hubTarget(w.fs, w.root, target)
		require.Error(t, err, target)
		assert.Contains(t, err.Error(), "are not the same directory", target)
	}
	got, err := hubTarget(w.fs, w.root, "nothing")
	require.NoError(t, err)
	assert.Empty(t, got)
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
