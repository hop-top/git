package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// depsSharedScope lists what env gc and doctor look through for links into
// the store of hubPath's hopspace besides that hub's own worktrees: the
// worktrees of every hub git-hop knows of. Two --global clones of one
// repository share a hopspace, so a hub among them that cannot be read
// leaves no install known to be unused.
func depsSharedScope(fs afero.Fs, hubPath, hopspacePath string, repo config.RepoConfig) services.LinkScope {
	// A hopspace outside its hub is one other hubs can have too.
	shared := state.ResolvePath(hopspacePath) != state.ResolvePath(hubPath)
	unread := func(format string, args ...any) string {
		if !shared {
			return ""
		}
		return fmt.Sprintf(format, args...)
	}

	_, worktrees, err := depsLinkScope(fs, hubPath)
	st, stateErr := state.LoadState(fs)
	if err := errors.Join(err, stateErr); err != nil {
		return services.LinkScope{Unread: unread("the hubs sharing this store cannot be listed (%v): repair state.json in %s, or move it away",
			err, state.GetStateHome())}
	}
	scope := services.LinkScope{Worktrees: worktrees, Complete: true}
	if !shared {
		return scope
	}
	for _, r := range st.Repositories {
		if r.Org != repo.Org || r.Repo != repo.Repo {
			continue
		}
		for _, wt := range r.Worktrees {
			scope.Sharing = append(scope.Sharing, wt.Path)
		}
		for _, h := range r.Hubs {
			if h.Mode == state.HubModeLocal || filepath.Clean(h.Path) == filepath.Clean(hubPath) {
				continue
			}
			if _, err := fs.Stat(h.Path); errors.Is(err, os.ErrNotExist) {
				scope.Unread = fmt.Sprintf("the hub %s, which may use it, is gone: run git hop prune", h.Path)
				continue
			}
			hub, err := hop.LoadHub(fs, h.Path)
			if err != nil {
				scope.Unread = fmt.Sprintf("the hub %s, which may use it, cannot be read (%v): repair its hop.json or make it readable, or delete the folder and run git hop prune", h.Path, err)
				continue
			}
			if hop.ResolveHopspacePath(h.Path, hub.Config.Repo) == hopspacePath {
				// Git's list too: a worktree git hop add is still setting up.
				for _, wt := range gcWorktrees(fs, h.Path) {
					scope.Sharing = append(scope.Sharing, wt)
				}
			}
		}
	}
	return scope
}
