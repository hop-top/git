package cmd

import (
	"path/filepath"
	"sort"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// hopspaceHub is a hub that may use a hopspace: one its hop.json records
// worktrees of, or one state records.
type hopspaceHub struct {
	path string
	// repo and recorded are state's entry of the hub, both nil when only
	// the hopspace records it.
	repo     *state.RepositoryState
	recorded *state.HubState
}

// hopspaceHubs lists the hubs that may use the hopspace at hopspacePath,
// each once, leaving out the one at skip: those its own records name, then
// those of st that want selects. It takes both because either can have
// lost some. The records come with it; when they cannot be read, so does
// the error, and the hubs are st's alone.
func hopspaceHubs(fs afero.Fs, st *state.State, hopspacePath, skip string, want func(*state.RepositoryState, *state.HubState) bool) ([]hopspaceHub, []config.HopspaceBranch, error) {
	var hubs []hopspaceHub
	seen := []string{skip}
	add := func(h hopspaceHub) {
		if !containsPath(seen, h.path) {
			seen = append(seen, h.path)
			hubs = append(hubs, h)
		}
	}

	var records []config.HopspaceBranch
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	if err == nil {
		keys := make([]string, 0, len(hs.Config.Branches))
		for k := range hs.Config.Branches {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rec := hs.Config.Branches[k]
			records = append(records, rec)
			if rec.Hub != "" {
				repo, recorded := stateHubAt(st, rec.Hub)
				add(hopspaceHub{path: rec.Hub, repo: repo, recorded: recorded})
			}
		}
	}

	for _, repo := range st.Repositories {
		for _, h := range repo.Hubs {
			if h != nil && want(repo, h) {
				add(hopspaceHub{path: h.Path, repo: repo, recorded: h})
			}
		}
	}
	return hubs, records, err
}

// stateHubAt returns st's entry of the hub at path, in any repository.
func stateHubAt(st *state.State, path string) (*state.RepositoryState, *state.HubState) {
	for _, repo := range st.Repositories {
		for _, h := range repo.Hubs {
			if h != nil && state.SamePath(h.Path, path) {
				return repo, h
			}
		}
	}
	return nil, nil
}

// hopspaceRecordsPath is the file a hopspace records its worktrees in.
func hopspaceRecordsPath(hopspacePath string) string {
	return filepath.Join(hopspacePath, "hop.json")
}
