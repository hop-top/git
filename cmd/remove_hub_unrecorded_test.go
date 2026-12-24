package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// unrecordedFixture writes two --global hubs sharing a hopspace whose
// records name both, with a state that records only the first: the
// second's entry was lost.
func unrecordedFixture(t *testing.T) (fs afero.Fs, g1, g2, hopspacePath string) {
	t.Helper()
	isolateDoctorPaths(t)
	fs = afero.NewMemMapFs()
	g1, g2 = "/hubs/g1", "/hubs/g2"
	hubFixture(t, fs, g1, true)
	hubFixture(t, fs, g2, true)
	hopspacePath = sharedHopspaceFixture(t, fs, map[string]bool{g1: true})
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	require.NoError(t, err)
	for _, hub := range []string{g1, g2} {
		require.NoError(t, hs.RegisterBranch(hub, "main", filepath.Join(hub, "hops", "main")))
	}
	return fs, g1, g2, hopspacePath
}

// assertRemoveKeeps previews and then removes the hub at hubPath: both
// keep the hopspace and give why, and the hub goes.
func assertRemoveKeeps(t *testing.T, fs afero.Fs, hubPath, hopspacePath, why string) {
	t.Helper()
	stdout, stderr := captureRemoveOutput(t, func() { previewRemoveHub(fs, hubPath, true, false) })
	assert.Contains(t, stdout+stderr, "Would keep hopspace data at "+hopspacePath+": ")
	assert.Contains(t, stdout+stderr, why)

	stdout, stderr = captureRemoveOutput(t, func() { removeHub(fs, hubPath, false) })
	assert.Contains(t, stdout+stderr, "Keeping hopspace data at "+hopspacePath+": ")
	assert.Contains(t, stdout+stderr, why)

	assert.NotContains(t, stdout+stderr, "Failed to drop")
	hint := "it is removed along with the last hub that uses it"
	if !strings.HasPrefix(why, "still used by") {
		hint = "delete it by hand once no worktree links into it"
	}
	assert.NotContains(t, stdout+stderr, "volume data is not needed")
	assert.Contains(t, stdout+stderr, hint)

	exists, _ := afero.DirExists(fs, hopspacePath)
	assert.True(t, exists, "the hopspace must be kept")
	gone, _ := afero.DirExists(fs, hubPath)
	assert.False(t, gone, "the hub itself is removed")
}

// A hub state.json no longer records still uses the shared hopspace: its
// records say so.
func TestRemoveHub_HubOnlyTheHopspaceRecords(t *testing.T) {
	t.Run("readable", func(t *testing.T) {
		fs, g1, g2, hopspacePath := unrecordedFixture(t)
		assertRemoveKeeps(t, fs, g1, hopspacePath, "still used by "+g2)
	})
	t.Run("state file gone", func(t *testing.T) {
		fs, g1, g2, hopspacePath := unrecordedFixture(t)
		require.NoError(t, fs.Remove(filepath.Join(state.GetStateHome(), "state.json")))
		assertRemoveKeeps(t, fs, g1, hopspacePath, "still used by "+g2)
	})
	t.Run("hop.json unreadable", func(t *testing.T) {
		fs, g1, g2, hopspacePath := unrecordedFixture(t)
		require.NoError(t, afero.WriteFile(fs, filepath.Join(g2, "hop.json"), []byte("{"), 0o644))
		assertRemoveKeeps(t, fs, g1, hopspacePath, "the hub "+g2+", which may use it, cannot be read")
	})
	// It may have been moved, its worktrees still linking into the store.
	t.Run("directory gone", func(t *testing.T) {
		fs, g1, g2, hopspacePath := unrecordedFixture(t)
		require.NoError(t, fs.RemoveAll(g2))
		assertRemoveKeeps(t, fs, g1, hopspacePath, "the hub "+g2+", which may use it, is gone")
	})
	t.Run("no longer global", func(t *testing.T) {
		fs, g1, g2, hopspacePath := unrecordedFixture(t)
		hubFixture(t, fs, g2, false)

		removeHub(fs, g1, false)

		exists, _ := afero.DirExists(fs, hopspacePath)
		assert.False(t, exists, "the hub's own marker decides")
	})
}

// statDenied refuses to stat path, as a directory under one the user may
// not search.
type statDenied struct {
	afero.Fs
	path string
}

func (f statDenied) Stat(name string) (os.FileInfo, error) {
	if name == f.path {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrPermission}
	}
	return f.Fs.Stat(name)
}

// A recorded hub that cannot be looked at is not one that is gone.
func TestRemoveHub_RecordedHubThatCannotBeStatted(t *testing.T) {
	isolateDoctorPaths(t)
	fs := afero.NewMemMapFs()
	g1, g2 := "/hubs/g1", "/hubs/g2"
	hubFixture(t, fs, g1, true)
	hubFixture(t, fs, g2, true)
	hopspacePath := sharedHopspaceFixture(t, fs, map[string]bool{g1: true, g2: true})

	removeHub(statDenied{Fs: fs, path: g2}, g1, false)

	exists, _ := afero.DirExists(fs, hopspacePath)
	assert.True(t, exists, "g2 may use it")
}

// Records that cannot be read, or that are lost, may name another hub.
func TestRemoveHub_HopspaceRecordsUnknown(t *testing.T) {
	t.Run("unreadable", func(t *testing.T) {
		fs, g1, _, hopspacePath := unrecordedFixture(t)
		hopJSON := filepath.Join(hopspacePath, "hop.json")
		require.NoError(t, afero.WriteFile(fs, hopJSON, []byte("{"), 0o644))
		assertRemoveKeeps(t, fs, g1, hopspacePath, "cannot read "+hopJSON)
	})
	t.Run("missing", func(t *testing.T) {
		fs, g1, _, hopspacePath := unrecordedFixture(t)
		hopJSON := filepath.Join(hopspacePath, "hop.json")
		require.NoError(t, fs.Remove(hopJSON))
		assertRemoveKeeps(t, fs, g1, hopspacePath, hopJSON+" is missing")
	})
}

// Earlier releases keyed records by branch and named no hub in them.
func TestRemoveHub_RecordsWithoutAHub(t *testing.T) {
	record := func(t *testing.T, worktree string) (afero.Fs, string, string) {
		t.Helper()
		isolateDoctorPaths(t)
		fs := afero.NewMemMapFs()
		g1 := "/hubs/g1"
		hubFixture(t, fs, g1, true)
		hopspacePath := sharedHopspaceFixture(t, fs, map[string]bool{g1: true})
		require.NoError(t, config.NewWriter(fs).WriteHopspaceConfig(hopspacePath, &config.HopspaceConfig{
			Branches: map[string]config.HopspaceBranch{"feat": {Exists: true, Path: worktree}},
		}))
		return fs, g1, hopspacePath
	}
	t.Run("another hub's worktree", func(t *testing.T) {
		worktree := "/hubs/g2/hops/feat"
		fs, g1, hopspacePath := record(t, worktree)
		require.NoError(t, fs.MkdirAll(worktree, os.ModePerm))
		assertRemoveKeeps(t, fs, g1, hopspacePath, "the worktree "+worktree)
	})
	// hop.worktreeLocation can put a hub's worktrees outside it.
	t.Run("its own worktree outside it", func(t *testing.T) {
		worktree := "/elsewhere/feat"
		fs, g1, hopspacePath := record(t, worktree)
		require.NoError(t, fs.MkdirAll(worktree, os.ModePerm))
		hub, err := hop.LoadHub(fs, g1)
		require.NoError(t, err)
		require.NoError(t, hub.Update(func(cfg *config.HubConfig) error {
			cfg.Branches["feat"] = config.HubBranch{Path: worktree, HopspaceBranch: "feat"}
			return nil
		}))

		// Listed, not removed: in the real run it is gone by the time the
		// hopspace is decided.
		stdout, stderr := captureRemoveOutput(t, func() { previewRemoveHub(fs, g1, true, false) })
		assert.Contains(t, stdout+stderr, "Would remove hopspace data at "+hopspacePath)
	})
	for name, worktree := range map[string]string{
		"its own worktree":     "/hubs/g1/hops/feat",
		"a worktree not there": "/hubs/g2/hops/feat",
	} {
		t.Run(name, func(t *testing.T) {
			fs, g1, hopspacePath := record(t, worktree)
			if name == "its own worktree" {
				require.NoError(t, fs.MkdirAll(worktree, os.ModePerm))
			}

			stdout, stderr := captureRemoveOutput(t, func() { previewRemoveHub(fs, g1, true, false) })
			assert.Contains(t, stdout+stderr, "Would remove hopspace data at "+hopspacePath)
			removeHub(fs, g1, false)

			exists, _ := afero.DirExists(fs, hopspacePath)
			assert.False(t, exists)
		})
	}
}

// A --global hub that was moved: state records it at its old path, and so
// do the hopspace's records.
func TestRemoveHub_MovedHubStateStillRecords(t *testing.T) {
	for name, deleteVolumes := range map[string]bool{"volumes kept": false, "--delete-volumes": true} {
		t.Run(name, func(t *testing.T) {
			fs, g1, g2, hopspacePath := unrecordedFixture(t)
			sharedHopspaceState(t, fs, map[string]bool{g1: true, g2: true})
			volume := filepath.Join(hopspacePath, "volumes", "other", "data")
			require.NoError(t, afero.WriteFile(fs, volume, []byte("v"), 0o644))
			require.NoError(t, fs.Rename(g2, "/hubs/g2new"))

			stdout, stderr := captureRemoveOutput(t, func() { previewRemoveHub(fs, g1, true, deleteVolumes) })
			assert.Contains(t, stdout+stderr, "Would keep hopspace data at "+hopspacePath+": the hub "+g2+", which may use it, is gone")

			stdout, stderr = captureRemoveOutput(t, func() { removeHub(fs, g1, deleteVolumes) })
			assert.Contains(t, stdout+stderr, "the hub "+g2+", which may use it, is gone")
			assert.Contains(t, stdout+stderr, "if that hub was deleted, 'git hop prune --all' forgets it; "+
				"delete it by hand once no worktree links into it and its volume data is not needed")
			exists, _ := afero.Exists(fs, volume)
			assert.True(t, exists, "another hub's volume data stays")
		})
	}
}

// The hint names doctor --fix for a gone hub that state has lost.
func TestRemoveHub_GoneUnrecordedHubHint(t *testing.T) {
	fs, g1, g2, hopspacePath := unrecordedFixture(t)
	g3 := "/hubs/g3"
	hubFixture(t, fs, g3, true)
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	require.NoError(t, err)
	require.NoError(t, hs.RegisterBranch(g3, "main", filepath.Join(g3, "hops", "main")))
	require.NoError(t, fs.RemoveAll(g2))

	stdout, stderr := captureRemoveOutput(t, func() { removeHub(fs, g1, false) })

	assert.Contains(t, stdout+stderr, "'git hop doctor --fix' in another hub forgets it")
}

// A second entry for a hub's directory, left by another repository that
// had a hub there, must not decide for the entry that uses the hopspace,
// whichever repository is looked at first.
func TestRemoveHub_HubStateListsTwice(t *testing.T) {
	for _, stale := range []string{"github.com/aaa/old", "github.com/zzz/old"} {
		t.Run(stale, func(t *testing.T) {
			isolateDoctorPaths(t)
			fs := afero.NewMemMapFs()
			g1, g2 := "/hubs/g1", "/hubs/g2"
			hubFixture(t, fs, g1, true)
			require.NoError(t, afero.WriteFile(fs, filepath.Join(g2, "hop.json"), []byte("{"), 0o644))
			hopspacePath := sharedHopspaceFixture(t, fs, map[string]bool{g1: true, g2: true})
			require.NoError(t, state.Update(fs, func(st *state.State) error {
				st.Repositories[stale] = &state.RepositoryState{
					Org: "old", Repo: "thing",
					Hubs: []*state.HubState{{Path: g2, Mode: state.HubModeLocal}},
				}
				return nil
			}))

			assertRemoveKeeps(t, fs, g1, hopspacePath, "still used by "+g2)
		})
	}
}

// With state unreadable the hopspace is not to be deleted by hand.
func TestRemoveHub_UnreadableStateHint(t *testing.T) {
	fs, g1, _, _ := unrecordedFixture(t)
	require.NoError(t, afero.WriteFile(fs, filepath.Join(state.GetStateHome(), "state.json"), []byte("{"), 0o644))

	stdout, stderr := captureRemoveOutput(t, func() { removeHub(fs, g1, false) })

	assert.Contains(t, stdout+stderr, "repair state.json; it is removed along with the last hub that uses it")
	assert.NotContains(t, stdout+stderr, "by hand")
}

// Removing a default hub does not take the data-home hopspace from a
// --global hub state has lost.
func TestRemoveHub_DefaultHubBesideAnUnrecordedGlobalOne(t *testing.T) {
	fs, g1, g2, hopspacePath := unrecordedFixture(t)
	local := "/hubs/local"
	hubFixture(t, fs, local, false)
	sharedHopspaceState(t, fs, map[string]bool{local: false})
	require.NoError(t, fs.RemoveAll(g1))

	stdout, stderr := captureRemoveOutput(t, func() { previewRemoveHub(fs, local, true, false) })
	assert.Contains(t, stdout+stderr, "Would keep hopspace data at "+hopspacePath)
	stdout, stderr = captureRemoveOutput(t, func() { removeHub(fs, local, false) })
	assert.Contains(t, stdout+stderr, g2)
	exists, _ := afero.DirExists(fs, hopspacePath)
	assert.True(t, exists)
}

// Three hubs of an earlier release, state lost: the records a kept
// removal leaves still count at the next one.
func TestRemoveHub_RecordsWithoutAHubSurviveARemoval(t *testing.T) {
	isolateDoctorPaths(t)
	fs := afero.NewMemMapFs()
	g1, g2, g3 := "/hubs/g1", "/hubs/g2", "/hubs/g3"
	for _, hub := range []string{g1, g2, g3} {
		hubFixture(t, fs, hub, true)
	}
	hopspacePath := sharedHopspaceFixture(t, fs, nil)
	require.NoError(t, config.NewWriter(fs).WriteHopspaceConfig(hopspacePath, &config.HopspaceConfig{
		Branches: map[string]config.HopspaceBranch{
			"feat": {Exists: true, Path: g2 + "/hops/main"},
			"main": {Exists: true, Path: g3 + "/hops/main"},
		},
	}))

	removeHub(fs, g1, false)
	removeHub(fs, g3, false)

	exists, _ := afero.DirExists(fs, hopspacePath)
	assert.True(t, exists, "g2 may use it")
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	require.NoError(t, err)
	assert.Equal(t, g2+"/hops/main", hs.Config.Branches["feat"].Path)
}

// A known hub that does not use the hopspace accounts for the worktrees
// its hop.json lists, outside it too.
func TestRemoveHub_RecordWithoutAHubOfAKnownHubOutsideIt(t *testing.T) {
	isolateDoctorPaths(t)
	fs := afero.NewMemMapFs()
	g1, local, worktree := "/hubs/g1", "/hubs/local", "/elsewhere/feat"
	hubFixture(t, fs, g1, true)
	hubFixture(t, fs, local, false)
	require.NoError(t, fs.MkdirAll(worktree, 0o755))
	hub, err := hop.LoadHub(fs, local)
	require.NoError(t, err)
	require.NoError(t, hub.Update(func(cfg *config.HubConfig) error {
		cfg.Branches["feat"] = config.HubBranch{Path: worktree, HopspaceBranch: "feat"}
		return nil
	}))
	hopspacePath := sharedHopspaceFixture(t, fs, map[string]bool{g1: true, local: false})
	require.NoError(t, config.NewWriter(fs).WriteHopspaceConfig(hopspacePath, &config.HopspaceConfig{
		Branches: map[string]config.HopspaceBranch{"feat": {Exists: true, Path: worktree}},
	}))

	removeHub(fs, g1, false)

	exists, _ := afero.DirExists(fs, hopspacePath)
	assert.False(t, exists)
}
