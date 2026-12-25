package cmd

import (
	"fmt"
	"path/filepath"
	"sort"

	"github.com/spf13/afero"

	"hop.top/git/internal/cli"
	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hooks"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/repoid"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// previewRemoveBranch reports what `git hop remove <branch>` would do
// without doing any of it: no detector action, hook, git, filesystem,
// hop.json, hopspace, state or symlink write. The safety gate is evaluated
// exactly as the real run evaluates it, and a removal it or the worktree
// removal would refuse fails here too. It returns the record the removal
// would produce.
func previewRemoveBranch(fs afero.Fs, g git.GitInterface, hub *hop.Hub, hubPath, branch string, force, noVerify, noPrompt bool, opts removeOptions) removeRecord {
	worktreePath := config.ResolveWorktreePath(hub.Config.Branches[branch].Path, hubPath)
	absWorktree, _ := filepath.Abs(worktreePath)

	gateRequired := false
	var checked compareTarget
	if _, err := fs.Stat(absWorktree); err == nil {
		checked = targetFor(g, hub, absWorktree, branch, opts.Base)
		safety := inspectRemoveSafety(fs, g, hubPath, absWorktree, resolveWorktreeBranch(g, absWorktree, absWorktree, branch), checked)
		output.Info("[dry-run] Safety check for '%s': %s", branch, describeSafety(safety))
		if err := removeGate(safety, force, noVerify); err != nil {
			refuseDryRun(fmt.Sprintf("remove '%s'", branch), err)
		}
		gateRequired = safety.risky()
	} else {
		output.Info("[dry-run] Worktree for '%s' is missing on disk; safety check skipped", branch)
	}

	if !noPrompt && gateRequired {
		output.Info("[dry-run] Would ask for confirmation before removing '%s' (--no-prompt skips it)", branch)
	}

	rec, err := previewBranchRemoval(fs, g, hub, hubPath, branch, opts)
	if err != nil {
		refuseDryRun(fmt.Sprintf("remove '%s'", branch), err)
	}
	return rec.withTarget(checked)
}

// previewBranchRemoval reports the steps removeBranchWorktreeWithRemote
// would take for branch, in the order it takes them, and returns the
// record it would produce, or the error it would stop at: a detector
// failure, or a worktree removeWorktreeFiles would refuse.
func previewBranchRemoval(fs afero.Fs, g git.GitInterface, hub *hop.Hub, hubPath, branch string, opts removeOptions) (removeRecord, error) {
	worktreePath := config.ResolveWorktreePath(hub.Config.Branches[branch].Path, hubPath)
	repoID := repoid.For(hubPath, hub.Config.Repo)
	runner := hooks.NewRunner(fs).ForRepo(hub.Config.Repo.URI, hubPath)

	basePath := removalBasePath(fs, g, hub, hubPath, branch)
	if err := registeredRemovalInside(fs, g, basePath, worktreePath); err != nil {
		return removeRecord{}, err
	}
	if err := previewDetector(g, branch, hubPath, "finish"); err != nil {
		return removeRecord{}, fmt.Errorf("branch type detector failed: %v", err)
	}
	cli.PreviewHook(runner, "pre-worktree-remove", worktreePath, repoID)
	if err := checkWorktreeRemoval(fs, g, basePath, worktreePath); err != nil {
		return removeRecord{}, err
	}
	output.Info("[dry-run] Would remove worktree at %s", worktreePath)
	outcome := planBranchDeletion(g, basePath, resolveWorktreeBranch(g, basePath, worktreePath, branch), hub.Config.Repo.DefaultBranch, opts)
	previewBranchOutcome(outcome, opts.DeleteRemote)
	output.Info("[dry-run] Would remove '%s' from hop.json, hopspace and state", branch)
	cli.PreviewHook(runner, "post-worktree-remove", worktreePath, repoID)
	if !cli.PreviewCurrentBlocked(fs, hubPath) {
		previewCurrentAfterRemoval(fs, g, hub, hubPath, worktreePath)
	}
	rec := removeRecord{
		Kind:          removeKindWorktree,
		Branch:        branch,
		Path:          worktreePath,
		Removed:       true,
		RemoteDeleted: opts.DeleteRemote,
	}
	applyBranchOutcome(&rec, outcome)
	return rec, nil
}

// previewRemoveMerged is runRemoveMerged's preview: the same candidate
// list and per-candidate gate, with nothing removed. It returns the
// records the run would produce and how many candidates it would refuse;
// the caller fails when the real run would, i.e. when any would be.
func previewRemoveMerged(fs afero.Fs, g git.GitInterface, cwd string, force, noVerify, noPrompt bool, opts removeOptions) ([]removeRecord, int) {
	hubPath, err := hop.FindHub(fs, cwd)
	if err != nil {
		output.Fatal("Not in a hub: %v", err)
	}
	hub, err := hop.LoadHub(fs, hubPath)
	if err != nil {
		output.Fatal("Failed to load hub: %v", err)
	}

	toRemove, preSkipped := collectMergedCandidates(fs, g, hub, hubPath, cwd, opts.Base)
	recs := skippedRemoveRecords(preSkipped)
	for _, sk := range preSkipped {
		output.Info("Skipping %s: %s", sk.Branch, sk.Reason)
	}
	if len(toRemove) == 0 {
		output.Info("No merged worktrees to remove.")
		sortRemoveRecords(recs)
		return recs, 0
	}
	sort.Slice(toRemove, func(i, j int) bool { return toRemove[i].Branch < toRemove[j].Branch })

	if !noPrompt {
		output.Info("[dry-run] Would ask for confirmation before removing %d merged worktree(s) (--no-prompt skips it)", len(toRemove))
	}

	refused := 0
	for _, c := range toRemove {
		safety := inspectRemoveSafety(fs, g, hubPath, c.WorktreePath, c.GitBranch, c.Target)
		output.Info("[dry-run] Safety check for '%s': %s", c.Branch, describeSafety(safety))
		if err := removeGate(safety, force, noVerify); err != nil {
			output.Info("[dry-run] Would skip %s: %v", c.Branch, err)
			recs = append(recs, keptRemoveRecord(c, err.Error()))
			refused++
			continue
		}
		c.adopt(hub)
		rec, err := previewBranchRemoval(fs, g, hub, hubPath, c.Branch, opts)
		delete(hub.Config.Branches, c.Branch) // an adopted-in-memory entry
		if err != nil {
			output.Info("[dry-run] Would skip %s: %v", c.Branch, err)
			recs = append(recs, keptRemoveRecord(c, err.Error()))
			refused++
			continue
		}
		recs = append(recs, rec.withTarget(c.Target))
	}

	sortRemoveRecords(recs)
	return recs, refused
}

// previewRemoveHub reports what removing the hub at hubPath would delete,
// and returns the records removeHub would produce.
func previewRemoveHub(fs afero.Fs, hubPath string, noPrompt, deleteVolumes bool) []removeRecord {
	hub, err := hop.LoadHub(fs, hubPath)
	if err != nil {
		output.Fatal("Failed to load hub: %v", err)
	}
	if err := hubRemovalInside(fs, git.New(), hub, hubPath, deleteVolumes); err != nil {
		refuseDryRun("remove hub "+hubPath, err)
	}
	if !noPrompt {
		output.Info("[dry-run] Would ask for confirmation before removing hub %s (--no-prompt skips it)", hubPath)
	}
	ref := hop.RepoRefFor(hubPath, hub.Config.Repo)
	hubVols := newVolumeMove(fs, hubPath, hubPath, ref, services.HubKey(hubPath), deleteVolumes)

	branches := make([]string, 0, len(hub.Config.Branches))
	for name := range hub.Config.Branches {
		branches = append(branches, name)
	}
	sort.Strings(branches)
	recs := make([]removeRecord, 0, len(branches)+2)
	for _, name := range branches {
		worktreePath := config.ResolveWorktreePath(hub.Config.Branches[name].Path, hubPath)
		output.Info("[dry-run] Would remove worktree for branch '%s' at %s", name, worktreePath)
		recs = append(recs, removeRecord{Kind: removeKindWorktree, Branch: name, Path: worktreePath, Removed: true})
	}

	output.Info("[dry-run] Would remove hub directory %s", hubPath)
	hubVols.preview()
	recs = append(recs, volumesRecord(removeRecord{Kind: removeKindHub, Path: hubPath, Removed: true}, hubVols, hubVols.paths))
	repoID := repoid.For(hubPath, hub.Config.Repo)
	st, stErr := state.LoadState(fs)
	gone := removedHubAt(fs, st, hub, hubPath)
	if stErr == nil && st.Repositories[repoID] != nil {
		output.Info("[dry-run] Would remove %s", stateRemoval(repoID, gone, otherHubsInState(st, repoID, gone)))
	}
	d := dataHomeHopspaceFor(fs, st, stErr, hub, gone)
	switch {
	case !d.exists:
	case d.remove():
		output.Info("[dry-run] Would remove hopspace data at %s: %s", d.path, d.reason())
		vols := newVolumeMove(fs, d.path, d.path, ref, "hopspace", deleteVolumes)
		vols.preview()
		recs = append(recs, volumesRecord(d.record(true), vols, vols.paths))
	default:
		output.Info("[dry-run] Would keep hopspace data at %s: %s", d.path, d.reason())
		rec := d.record(false)
		if dir := hubVolumesIn(fs, d.path, hubPath); d.ofHub && dir != "" {
			rec.VolumePaths = []string{dir}
			rec.Volumes = volumesKept
			if deleteVolumes {
				rec.Volumes = volumesDeleted
				output.Info("[dry-run] Would delete volume data at %s (--delete-volumes)", dir)
			} else {
				output.Info("[dry-run] Would keep volume data at %s", dir)
			}
		}
		previewHubHopspaceRecords(fs, d, gone)
		recs = append(recs, rec)
	}
	return recs
}

// previewCurrentAfterRemoval says what removing the worktree at
// worktreePath does to 'current' (see updateCurrentToDefault): points it
// at the default branch's worktree, or, with none and 'current' naming the
// worktree being removed, creates the default branch's worktree and
// points it there, or drops it when there is nothing to create one from.
func previewCurrentAfterRemoval(fs afero.Fs, g git.GitInterface, hub *hop.Hub, hubPath, worktreePath string) {
	def := hub.Config.Repo.DefaultBranch
	if _, ok := hub.ResolveBranchWorktree(g, def); ok {
		output.Info("[dry-run] Would point 'current' at '%s'", def)
		return
	}
	if target, ok := currentTarget(fs, hubPath); ok && state.SamePath(target, worktreePath) {
		if defaultBranchHasSource(g, hubPath, def) {
			output.Info("[dry-run] Would create worktree for default branch '%s' and point 'current' at it", def)
			return
		}
		output.Info("[dry-run] Would remove 'current': default branch '%s' has no worktree and exists neither locally nor on origin", def)
	}
}
