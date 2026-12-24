package cmd

import (
	"errors"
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
	// others holds what a spelling through a symlink records that may not
	// be this hub's, the link having led elsewhere; mixed lists those
	// spellings.
	others map[hubWorktree]bool
	mixed  []string
}

// hubWorktree is a record's hub and worktree, as recorded.
type hubWorktree struct{ hub, worktree string }

// spellingsByDir lists, by worktree directory, the hub paths it is recorded
// under.
type spellingsByDir map[string]map[string]bool

func (s spellingsByDir) add(hubPath, worktree string) {
	if hubPath == "" || worktree == "" {
		return
	}
	dir := state.ResolvePath(worktree)
	if s[dir] == nil {
		s[dir] = map[string]bool{}
	}
	s[dir][state.WorktreeKey(hubPath)] = true
}

// of counts the hub paths the directory of worktree is recorded under.
func (s spellingsByDir) of(worktree string) int { return len(s[state.ResolvePath(worktree)]) }

// removedHubAt settles the paths of the hub at hubPath, of hub's
// repository, among those state (nil when unreadable) and the data-home
// hopspace record. Call it before anything is deleted.
func removedHubAt(fs afero.Fs, st *state.State, hub *hop.Hub, hubPath string) removedHub {
	r := removedHub{paths: []string{state.WorktreeKey(hubPath)}, others: map[hubWorktree]bool{}}

	var hubs []string
	var entries, ports []hubWorktree
	record := func(to *[]hubWorktree, hubPath, worktree string) {
		hubs = append(hubs, hubPath)
		*to = append(*to, hubWorktree{hubPath, worktree})
	}
	if st != nil {
		for _, e := range allHubEntries(st) {
			hubs = append(hubs, e.hub.Path)
		}
		for _, repo := range st.Repositories {
			for _, wt := range repo.Worktrees {
				if wt != nil {
					record(&entries, wt.HubPath, wt.Path)
				}
			}
		}
	}
	hopspacePath := hop.GetHopspacePath(hop.GetGitHopDataHome(), hop.RepoRefFor(hubPath, hub.Config.Repo))
	if hs, err := hop.LoadHopspace(fs, hopspacePath); err == nil {
		for _, rec := range hs.Config.Branches {
			record(&entries, rec.Hub, rec.Path)
		}
	}
	if cfg, err := config.NewLoader(fs).LoadPortsConfig(hopspacePath); err == nil {
		for key, e := range cfg.Branches {
			record(&ports, e.Hub, entryWorktree(key, e.Worktree))
		}
	}

	slices.Sort(hubs)
	for _, path := range slices.Compact(hubs) {
		if path != "" && state.SamePath(path, hubPath) && !slices.Contains(r.paths, state.WorktreeKey(path)) {
			r.paths = append(r.paths, state.WorktreeKey(path))
		}
	}

	spellings := spellingsByDir{}
	for _, e := range slices.Concat(entries, ports) {
		spellings.add(e.hub, e.worktree)
	}
	own := ownWorktrees(fs, hub, hubPath)
	var left []hubWorktree
	for i, e := range slices.Concat(entries, ports) {
		// Under a path that never led elsewhere it is this hub's.
		if !r.is(e.hub) || !throughLink(e.hub) {
			continue
		}
		// So is a worktree that is nowhere, by a path that says where it
		// was, and an entry naming none: evidence of no other hub.
		_, err := fs.Stat(e.worktree)
		missing := errors.Is(err, os.ErrNotExist)
		if missing && !throughLink(e.worktree) {
			continue
		}
		// Recorded under one path only, and this hub's.
		if own(e.worktree) && spellings.of(e.worktree) < 2 {
			continue
		}
		key := state.WorktreeKey(e.hub)
		other := hubWorktree{key, state.WorktreeKey(e.worktree)}
		r.others[other] = true
		if i >= len(entries) && missing {
			left = append(left, other)
		} else if !slices.Contains(r.mixed, key) {
			r.mixed = append(r.mixed, key)
		}
	}
	// prune leaves a gone worktree's ports entry, so one alone is no sign
	// of another hub, which has a record too: without one it is this hub's.
	for _, e := range left {
		if !slices.Contains(r.mixed, e.hub) {
			delete(r.others, e)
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
