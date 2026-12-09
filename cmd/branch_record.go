package cmd

import (
	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
)

// recordForBranch is the hop.json record of branch's worktree: the one
// whose directory has branch checked out, whatever its key, else the
// record keyed by branch (hub.ResolveBranchWorktree).
func recordForBranch(g git.GitInterface, hub *hop.Hub, branch string) (config.HubBranch, bool) {
	wt, ok := hub.ResolveBranchWorktree(g, branch)
	if !ok {
		return config.HubBranch{}, false
	}
	if rec, ok := hub.Config.Branches[wt.Key]; ok {
		return rec, true
	}
	return config.HubBranch{Path: wt.Path}, true
}

// recordKeyForBranch is the key of the hop.json record of branch's
// worktree; branch itself when no record is found.
func recordKeyForBranch(g git.GitInterface, hub *hop.Hub, branch string) string {
	if wt, ok := hub.ResolveBranchWorktree(g, branch); ok && wt.Key != "" {
		return wt.Key
	}
	return branch
}
