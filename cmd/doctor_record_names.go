package cmd

import (
	"encoding/json"
	"path/filepath"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/state"
)

// checkRecordNames reports hub records named after a branch other than
// the one git has checked out at their path (a default branch renamed
// after its worktree was made: next checked out in hops/main, recorded as
// main) and, under --fix, rekeys each to the checked-out branch. The
// directory stays where it is; only the record's key changes. A record
// whose checked-out branch already has a record of its own is reported
// and left, since rekeying would overwrite that one. Fork worktrees are
// named for their fork, not their branch, and detached worktrees have
// none: neither is a mismatch.
func checkRecordNames(fs afero.Fs, g git.GitInterface, hub *hop.Hub, hopspacePath string, opts doctorOpts, r *doctorReport) {
	out, err := g.WorktreeListPorcelain(hub.Path)
	if err != nil {
		return
	}
	listed := hop.ParseWorktreeListPorcelain(out)

	for _, key := range sortedBranchNames(hub) {
		rec, ok := hub.Config.Branches[key]
		if !ok || rec.Fork != nil || rec.Path == "" {
			continue
		}
		path := config.ResolveWorktreePath(rec.Path, hub.Path)
		branch := checkedOutAt(listed, hub.Path, path)
		if branch == "" || branch == key {
			continue
		}

		if _, taken := hub.Config.Branches[branch]; taken {
			output.Error("Record %s names %s, but %s is checked out there; %s has a record of its own", key, path, branch, branch)
			r.unfixableIssue(doctorCheckHub, key, "record named %s, but %s is checked out at %s, and %s already has a record", key, branch, path, branch)
			continue
		}
		output.Error("Record %s names %s, but %s is checked out there", key, path, branch)
		r.fixableIssue(doctorCheckHub, key, "record named %s, but %s is checked out at %s", key, branch, path)
		if !opts.fix {
			continue
		}
		if !opts.mutating() {
			output.Info("[dry-run] Would rekey record %s to %s", key, branch)
			r.repaired(opts, doctorCheckHub, key, "rekey record to %s", branch)
			continue
		}
		if err := rekeyRecord(fs, hub, hopspacePath, key, branch, path); err != nil {
			output.Error("Failed to rekey record %s to %s: %v", key, branch, err)
			r.failed(doctorCheckHub, key, "rekey record to %s: %v", branch, err)
			continue
		}
		output.Info("Rekeyed record %s to %s", key, branch)
		r.repaired(opts, doctorCheckHub, key, "rekey record to %s", branch)
	}
}

// rekeyRecord moves the hub's record, and the hopspace's, of the worktree
// at path from key to branch. The path, and with it the directory, are
// unchanged.
func rekeyRecord(fs afero.Fs, hub *hop.Hub, hopspacePath, key, branch, path string) error {
	rec := hub.Config.Branches[key]
	if err := hub.RenameBranch(key, branch, rec.Path); err != nil {
		return err
	}
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	if err != nil {
		return err
	}
	return hs.RenameBranch(hub.Path, key, branch, path, path)
}

// checkedOutAt is the branch git lists as checked out at path, "" when
// none, the worktree is detached, or it is the hub's bare repository.
func checkedOutAt(listed []hop.PorcelainWorktree, hubPath, path string) string {
	for _, wt := range listed {
		if wt.Bare || state.SamePath(wt.Path, hubPath) {
			continue
		}
		if state.SamePath(wt.Path, path) {
			return wt.Branch
		}
	}
	return ""
}

// checkStaleExists reports hopspace records marked as having no worktree
// (exists=false) whose directory is there, and under --fix registers them
// again, which marks them present. A record marked absent is passed over
// when git-hop looks for a worktree to run git from (findBaseWorktree).
func checkStaleExists(fs afero.Fs, hub *hop.Hub, hopspacePath string, opts doctorOpts, r *doctorReport) {
	hs, err := hop.LoadHopspace(fs, hopspacePath)
	if err != nil {
		// Reported by reconcileHopspaceBranches.
		return
	}
	marked := explicitlyAbsent(fs, hopspacePath)
	for _, key := range sortedBranchNames(hub) {
		rec := hub.Config.Branches[key]
		path := config.ResolveWorktreePath(rec.Path, hub.Path)
		entry, ok := hs.Entry(hub.Path, key, path)
		if !ok || entry.Exists || !marked[key] || hop.WorktreeAt(fs, path) != hop.WorktreePresent {
			continue
		}
		output.Error("Record %s is marked exists=false, but %s is there", key, path)
		r.fixableIssue(doctorCheckHub, key, "record marked exists=false, but its worktree is present at %s", path)
		if !opts.fix {
			continue
		}
		if !opts.mutating() {
			output.Info("[dry-run] Would mark record %s as existing", key)
			r.repaired(opts, doctorCheckHub, key, "mark record as existing")
			continue
		}
		if err := hs.RegisterBranch(hub.Path, key, path); err != nil {
			output.Error("Failed to mark record %s as existing: %v", key, err)
			r.failed(doctorCheckHub, key, "mark record as existing: %v", err)
			continue
		}
		output.Info("Marked record %s as existing", key)
		r.repaired(opts, doctorCheckHub, key, "mark record as existing")
	}
}

// explicitlyAbsent is the set of hop.json record keys whose exists member
// is written as false. A record without the member (one repair or add
// wrote) reads as false too, but says nothing.
func explicitlyAbsent(fs afero.Fs, hopspacePath string) map[string]bool {
	set := map[string]bool{}
	data, err := afero.ReadFile(fs, filepath.Join(hopspacePath, "hop.json"))
	if err != nil {
		return set
	}
	var doc struct {
		Branches map[string]struct {
			Exists *bool `json:"exists"`
		} `json:"branches"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return set
	}
	for k, b := range doc.Branches {
		if b.Exists != nil && !*b.Exists {
			set[k] = true
		}
	}
	return set
}
