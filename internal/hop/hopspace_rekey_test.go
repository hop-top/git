package hop

import (
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"hop.top/git/internal/state"
)

// writeHubless writes a shared hopspace whose only record names no hub, under
// key, with a member git-hop does not model.
func writeHubless(t *testing.T, key, worktree string, extra string) (afero.Fs, *Hopspace) {
	t.Helper()
	fs := afero.NewMemMapFs()
	if _, err := InitHopspace(fs, sharedSpace, "u", "org", "repo", "main"); err != nil {
		t.Fatal(err)
	}
	doc := `{"repo":{"org":"org","repo":"repo"},"branches":{"` + key + `":{"exists":true,"path":"` + worktree + `"` + extra + `}}}`
	if err := afero.WriteFile(fs, filepath.Join(sharedSpace, "hop.json"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	hs, err := LoadHopspace(fs, sharedSpace)
	if err != nil {
		t.Fatal(err)
	}
	return fs, hs
}

// Moving a worktree whose record names no hub names the hub and the branch,
// so the record goes with the hub later. The record can be keyed by path, or
// by branch with the worktree outside the hub: by then git has moved it.
func TestRenameBranch_RecordNamingNoHub(t *testing.T) {
	const hub = "/g1/app"
	for name, c := range map[string]struct{ key, oldPath string }{
		"keyed by path":                    {"/g1/app/hops/feat", "/g1/app/hops/feat"},
		"keyed by branch, outside the hub": {"feat", "/elsewhere/feat"},
	} {
		t.Run(name, func(t *testing.T) {
			fs, hs := writeHubless(t, c.key, c.oldPath, `,"custom":"y"`)

			if err := hs.RenameBranch(hub, "feat", "feat2", c.oldPath, "/g1/app/hops/feat2"); err != nil {
				t.Fatal(err)
			}

			branches, _ := readHopJSONDoc(t, fs, sharedSpace)["branches"].(map[string]any)
			e, _ := branches["/g1/app/hops/feat2"].(map[string]any)
			if len(branches) != 1 || e == nil || e["hub"] != hub || e["branch"] != "feat2" || e["custom"] != "y" {
				t.Fatalf("branches = %v, want the one record of feat2, of %s, with its member", branches, hub)
			}
		})
	}
}

// A record of a worktree inside another known hub is not claimed: it names
// that hub, or none.
func TestRenameBranch_AnotherHubsRecordIsNotClaimed(t *testing.T) {
	const other = "/g2/app"
	for name, c := range map[string]struct{ key, hub string }{
		"keyed by path":   {other + "/hops/feat", ""},
		"keyed by branch": {"feat", other},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", "/state")
			fs, hs := writeHubless(t, c.key, other+"/hops/feat", "")
			writeStateHub(t, fs, other)

			if err := hs.RenameBranch("/g1/app", "feat", "feat2", other+"/hops/feat", "/g1/app/hops/feat2"); err != nil {
				t.Fatal(err)
			}

			e, ok := hs.Config.Branches["/g1/app/hops/feat2"]
			if !ok || e.Hub != c.hub {
				t.Errorf("record = %+v, %v; want hub %q", e, ok, c.hub)
			}
		})
	}
}

// Members git-hop does not model stay under the branch key when the branch's
// packageManagers do, as the migration keeps them.
func TestRegisterBranch_UnmodeledMembersStayWithPackageManagers(t *testing.T) {
	const worktree = "/elsewhere/feat"
	fs, hs := writeHubless(t, "feat", worktree, `,"custom":"y","packageManagers":{"npm":{"installCmd":["npm","ci"]}}`)
	if err := fs.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := hs.RegisterBranch("/g1/app", "feat", worktree); err != nil {
		t.Fatal(err)
	}

	branches, _ := readHopJSONDoc(t, fs, sharedSpace)["branches"].(map[string]any)
	settings, _ := branches["feat"].(map[string]any)
	record, _ := branches[worktree].(map[string]any)
	if settings["custom"] != "y" || settings["packageManagers"] == nil {
		t.Errorf("branches[feat] = %v, want the settings and the unmodeled member", settings)
	}
	if record == nil || record["custom"] != nil {
		t.Errorf("branches[%s] = %v, want the record without the branch's member", worktree, record)
	}
}

func writeStateHub(t *testing.T, fs afero.Fs, path string) {
	t.Helper()
	st := state.NewState()
	st.Repositories["github.com/org/repo"] = &state.RepositoryState{
		Org: "org", Repo: "repo",
		Hubs: []*state.HubState{{Path: path, Mode: state.HubModeGlobal}},
	}
	if err := state.SaveState(fs, st); err != nil {
		t.Fatal(err)
	}
}
