package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

	// kept collects the hubs the user has to act on. whenGone is what
	// clears the records of a deleted one.
	var kept unreadHubs
	addHub := func(path, whenGone string) {
		if _, err := fs.Stat(path); errors.Is(err, os.ErrNotExist) {
			kept.addGone(path, whenGone)
			return
		}
		hub, err := hop.LoadHub(fs, path)
		// The folder is there without it. A --global hub is its own bare
		// repository, so what else is in there decides the advice.
		if errors.Is(err, os.ErrNotExist) {
			if mayHoldRepository(fs, path) {
				kept.block("the hub %s, which may use it, has no hop.json but may still hold a repository or worktrees: "+
					"do not remove it; restore its hop.json", path)
				return
			}
			kept.addLeftover(path, whenGone)
			return
		}
		if err != nil {
			kept.block("the hub %s, which may use it, cannot be read (%v): repair its hop.json or make it readable", path, err)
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
	if reason := kept.reason(); reason != "" {
		scope.Unread = reason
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
