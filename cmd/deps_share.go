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

	// Each hub once; whenGone is what clears the records of a gone one.
	seen := []string{hubPath}
	addHub := func(path, whenGone string) {
		if containsPath(seen, path) {
			return
		}
		seen = append(seen, path)
		if _, err := fs.Stat(path); errors.Is(err, os.ErrNotExist) {
			scope.Unread = fmt.Sprintf("the hub %s, which may use it, is gone: run %s", path, whenGone)
			return
		}
		hub, err := hop.LoadHub(fs, path)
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

	var records map[string]config.HopspaceBranch
	switch hs, err := hop.LoadHopspace(fs, hopspacePath); {
	case err == nil:
		records = hs.Config.Branches
	case !errors.Is(err, os.ErrNotExist):
		scope.Unread = fmt.Sprintf("the hubs sharing this store cannot be listed (%v): repair %s",
			err, filepath.Join(hopspacePath, "hop.json"))
	}
	for _, rec := range records {
		if filepath.IsAbs(rec.Path) {
			scope.Sharing = append(scope.Sharing, rec.Path)
		}
		switch {
		case rec.Hub == "":
		case hubInState(st, rec.Hub):
			addHub(rec.Hub, "git hop prune")
		default:
			// prune goes by state; doctor drops these.
			addHub(rec.Hub, "git hop doctor --fix")
		}
	}
	for _, r := range st.Repositories {
		if r.Org != repo.Org || r.Repo != repo.Repo {
			continue
		}
		for _, wt := range r.Worktrees {
			scope.Sharing = append(scope.Sharing, wt.Path)
		}
		for _, h := range r.Hubs {
			if h != nil && h.Mode != state.HubModeLocal {
				addHub(h.Path, "git hop prune")
			}
		}
	}
	return scope
}
