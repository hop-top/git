package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// diskWorld is a real directory tree, which symlinks need, holding hubs of
// test/repo, their state and the data-home hopspace.
type diskWorld struct {
	t        *testing.T
	fs       afero.Fs
	root     string
	hopspace string
}

func newDiskWorld(t *testing.T) *diskWorld {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", filepath.Join(root, "home"))
	for _, v := range []string{"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "GIT_HOP_DATA_HOME"} {
		t.Setenv(v, filepath.Join(root, "xdg", v))
	}
	w := &diskWorld{t: t, fs: afero.NewOsFs(), root: root}
	w.hopspace = sharedHopspaceFixture(t, w.fs, nil)
	return w
}

func (w *diskWorld) path(name string) string { return filepath.Join(w.root, name) }

// hubs writes --global hubs.
func (w *diskWorld) hubs(names ...string) {
	for _, n := range names {
		hubFixture(w.t, w.fs, w.path(n), true)
	}
}

func (w *diskWorld) link(target, name string) {
	require.NoError(w.t, os.Symlink(w.path(target), w.path(name)))
}

// inState records the named hubs, --global, as the repository's hubs.
func (w *diskWorld) inState(names ...string) {
	hubs := map[string]bool{}
	for _, n := range names {
		hubs[w.path(n)] = true
	}
	sharedHopspaceState(w.t, w.fs, hubs)
}

// records registers a main worktree for each named hub in the hopspace.
func (w *diskWorld) records(names ...string) {
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(w.t, err)
	for _, n := range names {
		require.NoError(w.t, hs.RegisterBranch(w.path(n), "main", w.path(n+"/hops/main")))
	}
}

// add registers a worktree of branch, added through the hub spelled via.
func (w *diskWorld) add(via, branch string) {
	wt := w.path(via + "/hops/" + branch)
	require.NoError(w.t, w.fs.MkdirAll(wt, 0o755))
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(w.t, err)
	require.NoError(w.t, hs.RegisterBranch(w.path(via), branch, wt))
	require.NoError(w.t, state.Update(w.fs, func(st *state.State) error {
		return st.PutWorktree("github.com/test/repo", &state.WorktreeState{Path: wt, Branch: branch, HubPath: w.path(via)})
	}))
}

func (w *diskWorld) recordHubs() []string {
	hs, err := hop.LoadHopspace(w.fs, w.hopspace)
	require.NoError(w.t, err)
	var hubs []string
	for _, e := range hs.Config.Branches {
		hubs = append(hubs, e.Hub)
	}
	return hubs
}

func (w *diskWorld) write(name, content string) {
	require.NoError(w.t, os.WriteFile(name, []byte(content), 0o644))
}

var (
	keptLine    = regexp.MustCompile(`(?:Would keep|Keeping) hopspace data at \S+: (.*)`)
	droppedLine = regexp.MustCompile(`(?:Would drop|Dropped) (\d+) record\(s\)`)
	stateLine   = regexp.MustCompile(`(?:Would remove|Removed) ((?:hub \S+ from state.*|'\S+' from state|the worktrees of .*))`)
)

func matched(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func hopspaceRecord(recs []removeRecord) *removeRecord {
	for i := range recs {
		if recs[i].Kind == removeKindHopspace {
			return &recs[i]
		}
	}
	return nil
}

// removeAsPreviewed previews then removes the hub spelled name, checks that
// both gave the same answer, and returns the hopspace record and the output
// of the removal.
func (w *diskWorld) removeAsPreviewed(name string) (removeRecord, string) {
	t := w.t
	t.Helper()
	var preview, real []removeRecord
	out, errOut := captureRemoveOutput(t, func() { preview = previewRemoveHub(w.fs, w.path(name), true, false) })
	before := out + errOut
	out, errOut = captureRemoveOutput(t, func() { real = removeHub(w.fs, w.path(name), false) })
	after := out + errOut

	p, r := hopspaceRecord(preview), hopspaceRecord(real)
	require.NotNil(t, p, before)
	require.NotNil(t, r, after)
	assert.Equal(t, *p, *r, "dry run and removal disagree\n%s\n%s", before, after)
	assert.Equal(t, matched(keptLine, before), matched(keptLine, after))
	assert.Equal(t, matched(droppedLine, before), matched(droppedLine, after), "records\n%s\n%s", before, after)
	assert.Equal(t, matched(stateLine, before), matched(stateLine, after), "state")
	exists, _ := afero.DirExists(w.fs, w.hopspace)
	assert.Equal(t, !r.Removed, exists)
	return *r, after
}

// Every case of the table in "Removing a hub": what --dry-run says is what
// the removal does.
func TestRemoveHub_DryRunAgreesWithRemoval(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(w *diskWorld)
		remove string // default g1
		kept   string // part of the reason; "" means removed
	}{
		{name: "no other hub", setup: func(w *diskWorld) { w.hubs("g1"); w.inState("g1"); w.records("g1") }},
		{name: "another hub uses it", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1", "g2")
			w.inState("g1", "g2")
			w.records("g1", "g2")
		}},
		{name: "state unreadable", kept: "cannot tell", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.records("g1")
			w.write(filepath.Join(state.GetStateHome(), "state.json"), "{")
		}},
		{name: "records unreadable", kept: "cannot read", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			w.write(filepath.Join(w.hopspace, "hop.json"), "{")
		}},
		{name: "records missing", kept: "is missing", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			require.NoError(w.t, os.Remove(filepath.Join(w.hopspace, "hop.json")))
		}},
		{name: "recorded hub moved", kept: "is gone", setup: func(w *diskWorld) {
			w.hubs("g1", "g2")
			w.inState("g1", "g2")
			w.records("g1", "g2")
			require.NoError(w.t, os.Rename(w.path("g2"), w.path("g2b")))
		}},
		{name: "hub gone with no record", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1", "gone")
			w.records("g1")
		}},
		{name: "unrecorded hub unreadable", kept: "cannot be read", setup: func(w *diskWorld) {
			w.hubs("g1", "g2")
			w.inState("g1")
			w.records("g1", "g2")
			w.write(w.path("g2/hop.json"), "{")
		}},
		{name: "record naming no hub", kept: "recorded in it without its hub", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			require.NoError(w.t, os.MkdirAll(w.path("else"), 0o755))
			require.NoError(w.t, config.NewWriter(w.fs).WriteHopspaceConfig(w.hopspace, &config.HopspaceConfig{
				Branches: map[string]config.HopspaceBranch{"feat": {Exists: true, Path: w.path("else")}},
			}))
		}},
		{name: "global hub state records unreadable", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1", "g2")
			w.inState("g1", "g2")
			w.records("g1")
			w.write(w.path("g2/hop.json"), "{")
		}},
		{name: "other hub is local", setup: func(w *diskWorld) {
			w.hubs("g1")
			hubFixture(w.t, w.fs, w.path("local"), false)
			sharedHopspaceState(w.t, w.fs, map[string]bool{w.path("g1"): true, w.path("local"): false})
			w.records("g1")
		}},
		{name: "used through a symlink, records", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			w.records("g1")
			w.link("g1", "l")
			w.add("l", "feat")
		}},
		{name: "used through a symlink, state hub", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.link("g1", "l")
			w.inState("g1", "l")
		}},
		{name: "used through a chain of symlinks", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			w.link("g1", "l")
			w.link("l", "l2")
			w.add("l2", "feat")
		}},
		{name: "symlink to another hub", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1", "g2")
			w.inState("g1")
			w.records("g1")
			w.link("g2", "l")
			w.add("l", "feat")
		}},
		{name: "removed through a symlink", remove: "l", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			w.records("g1")
			w.link("g1", "l")
		}},
		{name: "removed through a symlink, the target has volumes", remove: "l", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.inState("g1")
			w.records("g1")
			w.link("g1", "l")
			dir := filepath.Join(w.hopspace, "volumes", services.HubKey(w.path("g1")), "db")
			require.NoError(w.t, os.MkdirAll(dir, 0o755))
			w.write(filepath.Join(dir, "data"), "v")
		}},
		{name: "removed through a symlink, target only recorded", remove: "l", kept: "still used by", setup: func(w *diskWorld) {
			w.hubs("g1")
			w.records("g1")
			w.link("g1", "l")
			w.inState("l")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newDiskWorld(t)
			c.setup(w)
			name := c.remove
			if name == "" {
				name = "g1"
			}
			rec, out := w.removeAsPreviewed(name)
			if c.kept == "" {
				assert.True(t, rec.Removed, out)
				return
			}
			assert.False(t, rec.Removed, out)
			assert.Contains(t, rec.Reason, c.kept)
		})
	}
}

// Every spelling of the removed hub loses its records, ports entries and
// state entries; another hub's stay.
func TestRemoveHub_DropsWhatEverySpellingRecorded(t *testing.T) {
	w := newDiskWorld(t)
	w.hubs("g1", "g2")
	w.inState("g1", "g2")
	w.records("g1", "g2")
	w.link("g1", "l")
	w.add("l", "feat")
	key := w.path("l/hops/feat")
	require.NoError(t, config.NewWriter(w.fs).WritePortsConfig(w.hopspace, &config.PortsConfig{
		Branches: map[string]config.BranchPorts{
			key: {Hub: w.path("l"), Branch: "feat"},
		},
	}))

	_, out := w.removeAsPreviewed("g1")

	assert.Equal(t, []string{w.path("g2")}, w.recordHubs(), out)
	ports, err := config.NewLoader(w.fs).LoadPortsConfig(w.hopspace)
	require.NoError(t, err)
	assert.Empty(t, ports.Branches)
	st, err := state.LoadState(w.fs)
	require.NoError(t, err)
	assert.Empty(t, st.Repositories["github.com/test/repo"].Worktrees)
	assert.Contains(t, out, "Dropped 2 record(s)")
}

// The hint of a kept hopspace says only what holds and names only commands
// that can be run.
func TestRemoveHub_KeptHopspaceHint(t *testing.T) {
	hint := func(w *diskWorld) string {
		_, out := w.removeAsPreviewed("g1")
		return out
	}
	const withLast = "it is removed along with the last hub that uses it"
	t.Run("used by one hub, another gone", func(t *testing.T) {
		w := newDiskWorld(t)
		w.hubs("g1", "g2", "g3")
		w.inState("g1", "g2", "g3")
		w.records("g1", "g2", "g3")
		require.NoError(t, os.Rename(w.path("g2"), w.path("g2b")))

		out := hint(w)

		assert.NotContains(t, out, withLast)
		assert.Contains(t, out, "the hub "+w.path("g2")+", which may use it, is gone: while that holds, "+
			"removing the last hub that uses it keeps it too; if that hub was deleted, "+
			"'git hop prune' (in another hub, or with --all) forgets it")
		// And it is so.
		w.removeAsPreviewed("g3")
	})
	t.Run("gone, recorded, no hub left", func(t *testing.T) {
		w := newDiskWorld(t)
		w.hubs("g1")
		w.inState("g1", "g2")
		w.records("g1", "g2")

		out := hint(w)

		assert.Contains(t, out, "if that hub was deleted, 'git hop prune --all' forgets it; delete it by hand")
		assert.NotContains(t, out, "another hub")
	})
	t.Run("gone, recorded, a local hub left", func(t *testing.T) {
		w := newDiskWorld(t)
		w.hubs("g1")
		hubFixture(t, w.fs, w.path("local"), false)
		sharedHopspaceState(t, w.fs, map[string]bool{w.path("g1"): true, w.path("local"): false, w.path("g2"): true})
		w.records("g1", "g2")

		assert.Contains(t, hint(w), "'git hop prune' (in another hub, or with --all) forgets it")
	})
	t.Run("gone, unrecorded, no hub left", func(t *testing.T) {
		w := newDiskWorld(t)
		w.hubs("g1")
		w.inState("g1")
		w.records("g1", "g2")

		out := hint(w)

		assert.Contains(t, out, "hint: delete it by hand once no worktree links into it")
		assert.NotContains(t, out, "git hop")
	})
	t.Run("gone, unrecorded, a hub uses it", func(t *testing.T) {
		w := newDiskWorld(t)
		w.hubs("g1", "g3")
		w.inState("g1", "g3")
		w.records("g1", "g2", "g3")

		assert.Contains(t, hint(w), "'git hop doctor --fix' in "+w.path("g3")+" forgets it")
	})
}
