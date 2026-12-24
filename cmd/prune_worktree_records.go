package cmd

import (
	"path/filepath"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// pruneWorktreeRecords drops what the hopspace of the hub at hubPath holds
// for its worktree of branch at wtPath, gone, whose hop.json entry prune
// drops: the record in a shared hopspace's hop.json, and the ports.json and
// volumes.json entries. Left behind, the record would later pass for
// another hub's. Volume data is never touched, and the entries stay when
// they are the only record of where some of it is. Under dryRun nothing is
// written. A failure is a warning.
func pruneWorktreeRecords(fs afero.Fs, repoID string, hub *hop.Hub, hubPath, branch, wtPath string, dryRun bool) []goneHubDrop {
	hsPath := hop.ResolveHopspacePath(hubPath, hub.Config.Repo)
	prefix := "Pruning"
	if dryRun {
		prefix = "[dry-run] Would prune"
	}
	var out []goneHubDrop
	drop := func(kind, what, key string) {
		file := filepath.Join(hsPath, goneHubRecordFiles[kind])
		output.Info("%s %s: %s:%s (%s) from %s", prefix, what, repoID, branch, key, file)
		out = append(out, goneHubDrop{rec: newPruneRecord(kind, repoID, branch, key, dryRun), file: file})
	}

	// A hub spelled through a symlink may have led elsewhere: what another
	// spelling records too is not surely this hub's.
	doubtful := func(string) bool { return false }
	if hs, err := hop.LoadHopspace(fs, hsPath); err == nil && hop.SharedHopspace(hsPath, hubPath) {
		spellings := spellingsByDir{}
		for _, e := range hs.Config.Branches {
			spellings.add(e.Hub, e.Path)
		}
		doubtful = func(hub string) bool { return throughLink(hub) && spellings.of(wtPath) > 1 }
		match := func(_ string, e config.HopspaceBranch) bool {
			return e.Hub != "" && state.SamePath(e.Hub, hubPath) && state.SamePath(e.Path, wtPath) && !doubtful(e.Hub)
		}
		keys := hs.Records(match)
		if len(keys) > 0 && !dryRun {
			if keys, err = hs.DropRecords(hubPath, match); err != nil {
				output.Warn("Failed to drop the record of %s from %s: %v", wtPath, filepath.Join(hsPath, "hop.json"), err)
			}
		}
		for _, k := range keys {
			drop(pruneKindHopspaceRecord, "hopspace record", k)
		}
	}

	entry, entryHub, volumes, found := services.WorktreeEnvEntry(fs, hsPath, hubPath, wtPath, branch)
	if !found || entryHub != "" && doubtful(entryHub) {
		return out
	}
	if dir := onlyRecorded(fs, hsPath, volumes); dir != "" {
		output.Info("Keeping the ports and volumes entry of %s: only it records the volume data at %s", wtPath, dir)
		return out
	}
	if !dryRun {
		if err := services.DropEnvEntry(fs, hsPath, hubPath, wtPath, branch); err != nil {
			output.Warn("Failed to update ports and volumes: %v", err)
			return out
		}
	}
	drop(pruneKindPortsEntry, "ports entry", entry.Key)
	if entry.Volumes {
		drop(pruneKindVolumesEntry, "volumes entry", entry.Key)
	}
	return out
}

// onlyRecorded is the first of volumes, a worktree's directories, holding
// data that only its entry points at: one outside the hopspace's volumes
// directory and basePath, where removals look anyway. "" when none.
func onlyRecorded(fs afero.Fs, hsPath string, volumes map[string]string) string {
	roots := []string{filepath.Join(hsPath, "volumes")}
	if cfg, err := config.NewLoader(fs).LoadVolumesConfig(hsPath); err == nil && cfg.BasePath != "" {
		roots = append(roots, cfg.BasePath)
	}
	for _, dir := range volumes {
		inRoot := false
		for _, root := range roots {
			if _, ok := below(dir, root); ok {
				inRoot = true
			}
		}
		if !inRoot && holdsData(fs, dir) {
			return dir
		}
	}
	return ""
}
