package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/repoid"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// depsSharedScope lists what env gc and doctor look through for links into
// the store of hubPath's hopspace besides that hub's own worktrees: the
// worktrees of every hub git-hop knows of. Two --global clones of one
// repository share a hopspace, so a hub among them that cannot be read
// leaves no install known to be unused. They are taken from state and from
// the hopspace's own records: either can have lost some.
func depsSharedScope(fs afero.Fs, hubPath, hopspacePath string, repo config.RepoConfig) services.LinkScope {
	// A hopspace outside its hub is one other hubs can have too.
	shared := hop.SharedHopspace(hopspacePath, hubPath)
	unread := func(format string, args ...any) string {
		if !shared {
			return ""
		}
		return fmt.Sprintf(format, args...)
	}

	_, worktrees, err := depsLinkScope(fs, hubPath)
	st, stateErr := state.LoadState(fs)
	if err := errors.Join(err, stateErr); err != nil {
		return services.LinkScope{Unread: unread("the hubs sharing this store cannot be listed (%v): repair state.json in %s",
			err, state.GetStateHome())}
	}
	scope := services.LinkScope{Worktrees: worktrees, Complete: true}
	if !shared {
		return scope
	}

	// whenGone is what clears the records of a deleted hub. A moved one
	// has to go back: its worktrees are recorded at the old place, so
	// their links from the new one can be missed.
	addHub := func(path, whenGone string) {
		if _, err := fs.Stat(path); errors.Is(err, os.ErrNotExist) {
			scope.Unread = fmt.Sprintf("the hub %s, which may use it, is gone: move it back if it was moved; if it was deleted, run %s", path, whenGone)
			return
		}
		hub, err := hop.LoadHub(fs, path)
		// The folder is there without it: nothing to repair, and the
		// records stay as long as the folder does.
		if errors.Is(err, os.ErrNotExist) {
			scope.Unread = fmt.Sprintf("the hub %s, which may use it, has no hop.json: if the folder is no longer a hub, "+
				"move out anything needed and remove it, then move the hub back there if it was moved, or run %s", path, whenGone)
			return
		}
		if err != nil {
			scope.Unread = fmt.Sprintf("the hub %s, which may use it, cannot be read (%v): repair its hop.json or make it readable", path, err)
			return
		}
		if state.SamePath(hop.ResolveHopspacePath(path, hub.Config.Repo), hopspacePath) {
			// Git's list too: a worktree git hop add is still setting up.
			for _, wt := range gcWorktrees(fs, path) {
				scope.Sharing = append(scope.Sharing, wt)
			}
		}
	}

	ofRepo := func(r *state.RepositoryState, h *state.HubState) bool {
		return r.Org == repo.Org && r.Repo == repo.Repo && h.Mode != state.HubModeLocal
	}
	hubs, records, err := hopspaceHubs(fs, st, hopspacePath, hubPath, ofRepo)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		scope.Unread = fmt.Sprintf("the hubs sharing this store cannot be listed (%v): repair %s",
			err, hopspaceRecordsPath(hopspacePath))
	}
	for _, h := range hubs {
		// prune goes by state; doctor drops the others.
		whenGone := "git hop doctor --fix"
		if len(h.recorded) > 0 {
			whenGone = pruneCommandFor(st, repoid.For(hubPath, repo), h.recorded)
		}
		addHub(h.path, whenGone)
	}
	for _, rec := range records {
		if filepath.IsAbs(rec.Path) {
			scope.Sharing = append(scope.Sharing, rec.Path)
		}
	}
	for _, r := range st.Repositories {
		if r.Org != repo.Org || r.Repo != repo.Repo {
			continue
		}
		for _, wt := range r.Worktrees {
			scope.Sharing = append(scope.Sharing, wt.Path)
		}
	}
	return scope
}

// pruneCommandFor is the prune that drops every one of entries when run in
// a hub of repoID. Plain prune covers that repository ID alone, and the
// hubs sharing a hopspace can have others: the same org and repo under
// another host.
func pruneCommandFor(st *state.State, repoID string, entries []hubEntry) string {
	current := st.Repositories[repoID]
	if slices.ContainsFunc(entries, func(e hubEntry) bool { return e.repo != current }) {
		return "git hop prune --all"
	}
	return "git hop prune"
}
