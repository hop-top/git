package cmd

import (
	"path/filepath"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/state"
)

// pruneWorktreeRecord drops the record that the hopspace the hub at hubPath
// shares holds for its worktree of branch at wtPath, gone, whose hop.json
// entry prune drops: left behind, it would later pass for another hub's.
// registry is git's worktree list; a worktree git still has elsewhere, moved
// with plain git, keeps the record. The ports.json and volumes.json entries
// stay: they alone say which ports and data are the worktree's. Under dryRun
// nothing is written. A failure is a warning.
func pruneWorktreeRecord(fs afero.Fs, repoID string, hub *hop.Hub, hubPath, branch, wtPath, registry string, dryRun bool) []goneHubDrop {
	hsPath := hop.ResolveHopspacePath(hubPath, hub.Config.Repo)
	if !hop.SharedHopspace(hsPath, hubPath) || worktreeElsewhere(fs, registry, branch, wtPath) {
		return nil
	}
	hs, err := hop.LoadHopspace(fs, hsPath)
	if err != nil {
		return nil
	}
	spellings := spellingsByDir{}
	for _, e := range hs.Config.Branches {
		spellings.add(e.Hub, e.Path)
	}
	match := func(_ string, e config.HopspaceBranch) bool {
		if e.Hub == "" || !state.SamePath(e.Hub, hubPath) || !state.SamePath(e.Path, wtPath) {
			return false
		}
		// A hub spelled through a symlink may have led elsewhere: what
		// another spelling records too is not surely this hub's.
		return !throughLink(e.Hub) || spellings.of(wtPath) < 2
	}
	file := filepath.Join(hsPath, goneHubRecordFiles[pruneKindHopspaceRecord])
	prefix := "[dry-run] Would prune"
	keys := hs.Records(match)
	if !dryRun {
		prefix = "Pruning"
		if len(keys) > 0 {
			if keys, err = hs.DropRecords(hubPath, match); err != nil {
				output.Warn("Failed to drop the record of %s from %s: %v", wtPath, file, err)
			}
		}
	}
	var out []goneHubDrop
	for _, k := range keys {
		output.Info("%s hopspace record: %s:%s (%s) from %s", prefix, repoID, branch, k, file)
		out = append(out, goneHubDrop{rec: newPruneRecord(pruneKindHopspaceRecord, repoID, branch, k, dryRun), file: file})
	}
	return out
}

// worktreeElsewhere reports whether git, by its worktree list, has branch
// checked out in a directory that is there and is not wtPath.
func worktreeElsewhere(fs afero.Fs, registry, branch, wtPath string) bool {
	for _, wt := range hop.ParseWorktreeListPorcelain(registry) {
		if wt.Branch == branch && !state.SamePath(wt.Path, wtPath) && hop.WorktreeDirPresent(fs, wt.Path) {
			return true
		}
	}
	return false
}
