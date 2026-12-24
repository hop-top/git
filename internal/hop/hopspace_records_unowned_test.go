package hop

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/config"
	"hop.top/git/internal/state"
)

const unownedPath = "/g3/app/hops/feat"

// unownedFixture writes a shared hopspace with a branch-keyed record of a
// worktree of no hub state knows, with the branch's settings, and that
// worktree when present.
func unownedFixture(t *testing.T, present bool) afero.Fs {
	t.Helper()
	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, filepath.Join(sharedSpace, "hop.json"), []byte(`{
  "repo": {"uri": "u", "org": "org", "repo": "repo", "defaultBranch": "main"},
  "branches": {
    "feat": {"exists": true, "path": "`+unownedPath+`",
      "packageManagers": {"npm": {"installCmd": ["npm", "ci"]}}}
  },
  "forks": {}
}`), 0o644))
	if present {
		require.NoError(t, fs.MkdirAll(unownedPath, 0o755))
	}
	return fs
}

func updateShared(t *testing.T, fs afero.Fs, hubPath string) map[string]config.HopspaceBranch {
	t.Helper()
	hs, err := LoadHopspace(fs, sharedSpace)
	require.NoError(t, err)
	require.NoError(t, hs.Update(hubPath, func(*config.HopspaceConfig) error { return errUnchanged }))
	hs, err = LoadHopspace(fs, sharedSpace)
	require.NoError(t, err)
	return hs.Config.Branches
}

type unstattable struct{ afero.Fs }

func (f unstattable) Stat(name string) (os.FileInfo, error) {
	if name == unownedPath {
		return nil, &os.PathError{Op: "stat", Path: name, Err: os.ErrPermission}
	}
	return f.Fs.Stat(name)
}

// A record of no known hub's worktree stays while the worktree is there
// or cannot be looked at, without a write, and moves once its hub is
// known.
func TestSharedHopspace_KeepsUnownedRecords(t *testing.T) {
	for name, fs := range map[string]afero.Fs{
		"on disk":        unownedFixture(t, true),
		"cannot checked": unstattable{unownedFixture(t, false)},
	} {
		t.Run(name, func(t *testing.T) {
			before, err := afero.ReadFile(fs, filepath.Join(sharedSpace, "hop.json"))
			require.NoError(t, err)

			updateShared(t, fs, "/g1/app")
			updateShared(t, fs, "/g1/app")

			after, err := afero.ReadFile(fs, filepath.Join(sharedSpace, "hop.json"))
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after))
			assert.Empty(t, hopJSONBackups(t, fs, sharedSpace))

			branches := updateShared(t, fs, "/g3/app")
			assert.Equal(t, "/g3/app", branches[unownedPath].Hub)
			assert.Equal(t, "feat", branches[unownedPath].Branch)
			assert.Empty(t, branches["feat"].Path)
			assert.NotEmpty(t, branches["feat"].PackageManagers)
		})
	}
}

func TestSharedHopspace_DropsUnownedRecordOfAGoneWorktree(t *testing.T) {
	branches := updateShared(t, unownedFixture(t, false), "/g1/app")

	assert.Empty(t, branches[unownedPath].Path)
	assert.Empty(t, branches["feat"].Path)
}

// Writing or removing the worktree of a record still under its branch
// leaves the branch's settings there.
func TestSharedHopspace_UnownedRecordKeepsBranchSettings(t *testing.T) {
	// A hub that does not hold the worktree, and state does not know.
	hub := "/g4/app"
	moved := state.WorktreeKey("/g4/moved")
	for name, change := range map[string]func(*Hopspace) error{
		"register": func(h *Hopspace) error { return h.RegisterBranch(hub, "feat", unownedPath) },
		"unregister": func(h *Hopspace) error {
			return h.UnregisterBranch(hub, "feat", unownedPath)
		},
		"rename": func(h *Hopspace) error {
			return h.RenameBranch(hub, "feat", "other", unownedPath, moved)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs := unownedFixture(t, true)
			hs, err := LoadHopspace(fs, sharedSpace)
			require.NoError(t, err)
			require.NoError(t, change(hs))

			hs, err = LoadHopspace(fs, sharedSpace)
			require.NoError(t, err)
			assert.NotEmpty(t, hs.Config.Branches["feat"].PackageManagers)
			assert.Empty(t, hs.Config.Branches["feat"].Path)
			switch name {
			case "register":
				assert.Equal(t, hub, hs.Config.Branches[unownedPath].Hub)
				assert.Empty(t, hs.Config.Branches[unownedPath].PackageManagers)
			case "rename":
				assert.Equal(t, moved, hs.Config.Branches[moved].Path)
			}
		})
	}
}
