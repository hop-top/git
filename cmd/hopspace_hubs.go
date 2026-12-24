package cmd

import (
	"maps"
	"path/filepath"
	"slices"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// hopspaceHub is a hub that may use a hopspace: one its hop.json records
// worktrees of, or one state records.
type hopspaceHub struct {
	path string
	// named is set when the hopspace's records name the hub.
	named bool
	// recorded is state's entries of the hub, none when only the
	// hopspace records it. There can be several: a repository that had a
	// hub at the same path may still list it.
	recorded []hubEntry
}

// hubEntry is an entry of a hub in state, and the repository listing it.
type hubEntry struct {
	repo *state.RepositoryState
	hub  *state.HubState
}

// hopspaceHubs lists the hubs that may use the hopspace at hopspacePath,
// each once, leaving out the one at skip: those its own records name, then
// those of st that want selects. It takes both because either can have
// lost some. The records come with it; when they cannot be read, so does
// the error, and the hubs are st's alone.
func hopspaceHubs(fs afero.Fs, st *state.State, hopspacePath, skip string, want func(*state.RepositoryState, *state.HubState) bool) ([]hopspaceHub, []config.HopspaceBranch, error) {
	var hubs []hopspaceHub
	seen := []string{skip}
	add := func(path string, named bool) {
		if !containsPath(seen, path) {
			seen = append(seen, path)
			hubs = append(hubs, hopspaceHub{path: path, named: named, recorded: hubEntriesAt(st, path)})
		}
	}

	var records []config.HopspaceBranch
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	if err == nil {
		for _, k := range slices.Sorted(maps.Keys(hs.Config.Branches)) {
			rec := hs.Config.Branches[k]
			records = append(records, rec)
			if rec.Hub != "" {
				add(rec.Hub, true)
			}
		}
	}

	for _, h := range allHubEntries(st) {
		if want(h.repo, h.hub) {
			add(h.hub.Path, false)
		}
	}
	return hubs, records, err
}

// allHubEntries returns every hub entry of st, by repository ID.
func allHubEntries(st *state.State) []hubEntry {
	var out []hubEntry
	for _, id := range slices.Sorted(maps.Keys(st.Repositories)) {
		repo := st.Repositories[id]
		for _, h := range repo.Hubs {
			if h != nil {
				out = append(out, hubEntry{repo: repo, hub: h})
			}
		}
	}
	return out
}

// hubEntriesAt returns st's entries of the hub at path.
func hubEntriesAt(st *state.State, path string) []hubEntry {
	return slices.DeleteFunc(allHubEntries(st), func(h hubEntry) bool {
		return !state.SamePath(h.hub.Path, path)
	})
}

// hopspaceRecordsPath is the file a hopspace records its worktrees in.
func hopspaceRecordsPath(hopspacePath string) string {
	return filepath.Join(hopspacePath, "hop.json")
}
