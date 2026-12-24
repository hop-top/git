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
	// stays lists, for a link, the other paths recorded for that
	// directory: a hub that outlives the removal.
	stays []string
}

// removedHubAt settles the paths of the hub at hubPath, of hub's
// repository, among those state (nil when unreadable) and the data-home
// hopspace record. Call it before anything is deleted.
func removedHubAt(fs afero.Fs, st *state.State, hub *hop.Hub, hubPath string) removedHub {
	r := removedHub{paths: []string{state.WorktreeKey(hubPath)}}
	if info, err := lstat(fs, r.paths[0]); err == nil {
		r.link = info.Mode()&os.ModeSymlink != 0
	}

	var recorded []string
	if st != nil {
		for _, e := range allHubEntries(st) {
			recorded = append(recorded, e.hub.Path)
		}
		for _, repo := range st.Repositories {
			for _, wt := range repo.Worktrees {
				if wt != nil {
					recorded = append(recorded, wt.HubPath)
				}
			}
		}
	}
	hopspacePath := hop.GetHopspacePath(hop.GetGitHopDataHome(), hop.RepoRefFor(hubPath, hub.Config.Repo))
	if hs, err := hop.LoadHopspace(fs, hopspacePath); err == nil {
		for _, rec := range hs.Config.Branches {
			recorded = append(recorded, rec.Hub)
		}
	}
	if ports, err := config.NewLoader(fs).LoadPortsConfig(hopspacePath); err == nil {
		for _, e := range ports.Branches {
			recorded = append(recorded, e.Hub)
		}
	}

	slices.Sort(recorded)
	for _, path := range slices.Compact(recorded) {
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
	return r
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

// is reports whether path, as recorded, names the removed hub.
func (r removedHub) is(path string) bool {
	return path != "" && slices.Contains(r.paths, state.WorktreeKey(path))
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
