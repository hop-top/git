package cmd

import (
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// removedHub is every path recorded for the hub a removal deletes. It is
// settled while the hub is still there: once its directory is gone, a
// symlink to it dangles and no longer resolves to it.
type removedHub struct {
	// paths are the spellings, the one given to remove first.
	paths []string
	// link is set when the path given to remove is itself a symlink: the
	// link goes, and the directory it leads to stays.
	link bool
	// stays lists, for a link, the other paths of that directory: a hub
	// that outlives the removal.
	stays []string
	// others holds what a spelling through a symlink records for
	// worktrees that are not this hub's, the link having led elsewhere;
	// mixed lists those spellings.
	others map[hubWorktree]bool
	mixed  []string
}

// hubWorktree is a record's hub and worktree, as recorded.
type hubWorktree struct{ hub, worktree string }

// removedHubAt settles the paths of the hub at hubPath, of hub's
// repository, among those state (nil when unreadable) and the data-home
// hopspace record. Call it before anything is deleted.
func removedHubAt(fs afero.Fs, st *state.State, hub *hop.Hub, hubPath string) removedHub {
	r := removedHub{paths: []string{state.WorktreeKey(hubPath)}, others: map[hubWorktree]bool{}}
	if info, err := lstat(fs, r.paths[0]); err == nil {
		r.link = info.Mode()&os.ModeSymlink != 0
	}

	var hubs []string
	var entries []hubWorktree
	record := func(hubPath, worktree string) {
		hubs = append(hubs, hubPath)
		entries = append(entries, hubWorktree{hubPath, worktree})
	}
	if st != nil {
		for _, e := range allHubEntries(st) {
			hubs = append(hubs, e.hub.Path)
		}
		for _, repo := range st.Repositories {
			for _, wt := range repo.Worktrees {
				if wt != nil {
					record(wt.HubPath, wt.Path)
				}
			}
		}
	}
	hopspacePath := hop.GetHopspacePath(hop.GetGitHopDataHome(), hop.RepoRefFor(hubPath, hub.Config.Repo))
	// The directories the hopspace records under a hub's own path.
	direct := map[string]bool{}
	if hs, err := hop.LoadHopspace(fs, hopspacePath); err == nil {
		for _, rec := range hs.Config.Branches {
			record(rec.Hub, rec.Path)
			if rec.Hub != "" && !throughLink(rec.Hub) {
				direct[state.ResolvePath(rec.Path)] = true
			}
		}
	}
	if ports, err := config.NewLoader(fs).LoadPortsConfig(hopspacePath); err == nil {
		for key, e := range ports.Branches {
			record(e.Hub, entryWorktree(key, e.Worktree))
		}
	}

	slices.Sort(hubs)
	for _, path := range slices.Compact(hubs) {
		switch {
		case path == "" || !state.SamePath(path, hubPath):
		case !r.link || sameEntry(path, hubPath):
			if !slices.Contains(r.paths, state.WorktreeKey(path)) {
				r.paths = append(r.paths, state.WorktreeKey(path))
			}
		default:
			r.stays = append(r.stays, path)
		}
	}
	if r.link {
		// Recorded or not: a hub moved behind the link may be neither.
		r.stays = append(r.stays, state.ResolvePath(hubPath))
	}

	own := ownWorktrees(fs, hub, hubPath)
	for _, e := range entries {
		if !r.is(e.hub) || !throughLink(e.hub) || own(e.worktree) && !direct[state.ResolvePath(e.worktree)] {
			continue
		}
		key := state.WorktreeKey(e.hub)
		r.others[hubWorktree{key, state.WorktreeKey(e.worktree)}] = true
		if !slices.Contains(r.mixed, key) {
			r.mixed = append(r.mixed, key)
		}
	}
	slices.Sort(r.mixed)
	return r
}

// throughLink reports whether path is, or goes through, a symlink: it may
// have led elsewhere when what is recorded under it was.
func throughLink(path string) bool {
	return state.ResolvePath(path) != state.WorktreeKey(path)
}

// ownWorktrees returns a function reporting whether a worktree is one of
// the hub at hubPath: listed in its hop.json, or in its directory.
func ownWorktrees(fs afero.Fs, hub *hop.Hub, hubPath string) func(string) bool {
	dir := state.ResolvePath(hubPath)
	return func(worktree string) bool {
		if worktree == "" {
			return false
		}
		for _, b := range hub.Config.Branches {
			if state.SamePath(config.ResolveWorktreePath(b.Path, hubPath), worktree) {
				return true
			}
		}
		if isWithinPath(state.WorktreeKey(worktree), dir) {
			return true
		}
		// Through a link, only what is there says where it is.
		_, err := fs.Stat(worktree)
		return err == nil && isWithinPath(state.ResolvePath(worktree), dir)
	}
}

// entryWorktree is the worktree of a ports.json entry: its own, or the
// path it is keyed by.
func entryWorktree(key, worktree string) string {
	if worktree == "" && filepath.IsAbs(key) {
		return key
	}
	return worktree
}

// sameEntry reports whether a and b name the same directory entry: unlike
// state.SamePath, a symlink differs from what it leads to.
func sameEntry(a, b string) bool {
	entry := func(p string) string {
		p = state.WorktreeKey(p)
		return filepath.Join(state.ResolvePath(filepath.Dir(p)), filepath.Base(p))
	}
	return entry(a) == entry(b)
}

// is reports whether path, as recorded, is a spelling of the removed hub.
func (r removedHub) is(path string) bool {
	return path != "" && slices.Contains(r.paths, state.WorktreeKey(path))
}

// owns reports whether what is recorded under hubPath for worktree is the
// removed hub's, and goes with it.
func (r removedHub) owns(hubPath, worktree string) bool {
	return r.is(hubPath) && !r.others[hubWorktree{state.WorktreeKey(hubPath), state.WorktreeKey(worktree)}]
}

// drops reports whether state's entry of the hub at path goes: a spelling
// of the removed hub under which nothing else is recorded.
func (r removedHub) drops(path string) bool {
	return r.is(path) && !slices.Contains(r.mixed, state.WorktreeKey(path))
}

// hubVolumes is the directory of the removed hub's volumes in the hopspace
// at hopspacePath, or "". A hub removed through a symlink has none to
// deal with: they belong to the directory that stays.
func (r removedHub) hubVolumes(fs afero.Fs, hopspacePath string) string {
	if r.link {
		return ""
	}
	return hubVolumesIn(fs, hopspacePath, r.paths[0])
}
