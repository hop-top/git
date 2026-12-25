package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/afero"
	"github.com/spf13/cobra"
	"hop.top/git/internal/cli"
	"hop.top/git/internal/config"
	"hop.top/git/internal/events"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/repoid"
	"hop.top/git/internal/state"
	"hop.top/kit/go/runtime/bus"
)

var mergeCmd = &cobra.Command{
	Use:   "merge [source-branch] <into-branch>",
	Short: "Merge a worktree branch into a receiving branch, then delete the source worktree",
	Long: `Merges the source branch into the receiving (into) branch, removes the source
worktree, and symlinks "current" to the receiving branch's worktree.

If only one argument is given, the current branch is used as the source.

A source worktree holding something that must not go with it (another hub,
a repository with linked worktrees, another worktree, an entry that cannot
be read; see 'git hop remove') is refused, and nothing is merged.

The source worktree is removed only through 'git worktree remove'. When
that cannot happen (git refuses, or the recorded directory is not a
worktree git has registered and is not empty), the merge stands but
merge exits 1, leaving the worktree, its hop.json entry and its branch.`,
	Args: cobra.RangeArgs(1, 2),
	Run: func(cmd *cobra.Command, args []string) {
		noFF, _ := cmd.Flags().GetBool("no-ff")
		deleteRemoteFlag, _ := cmd.Flags().GetBool("delete-remote")
		deleteRemote := resolveMergeDeleteRemote(
			deleteRemoteFlag,
			cmd.Flags().Changed("delete-remote"),
			config.NewGitConfig(),
		)

		fs := afero.NewOsFs()
		g := git.New()

		cwd, err := os.Getwd()
		if err != nil {
			output.Fatal("Failed to get current directory: %v", err)
		}

		hubPath, err := hop.FindHub(fs, cwd)
		if err != nil {
			output.Fatal("Not in a git-hop hub.")
		}

		hub, err := hop.LoadHub(fs, hubPath)
		if err != nil {
			output.Fatal("Failed to load hub: %v", err)
		}

		var sourceBranch, intoBranch string

		if len(args) == 1 {
			// Infer source from cwd
			intoBranch = args[0]
			sourceBranch, err = g.GetCurrentBranch(cwd)
			if err != nil || sourceBranch == "" {
				output.Fatal("Could not detect current branch. Use: git hop merge <source> <into>")
			}
			// Verify cwd is inside the source branch worktree
			if bc, ok := recordForBranch(g, hub, sourceBranch); ok {
				absWorktree, _ := filepath.Abs(config.ResolveWorktreePath(bc.Path, hubPath))
				// Refused too when it cannot be told.
				if inside, _ := cwdWithin(cwd, absWorktree); !inside {
					output.Fatal("Current directory is not inside the worktree for branch '%s'.", sourceBranch)
				}
			} else {
				output.Fatal("Current branch '%s' is not tracked in this hub.", sourceBranch)
			}
		} else {
			sourceBranch = args[0]
			intoBranch = args[1]
		}

		// Guard: cannot merge a branch into itself
		if sourceBranch == intoBranch {
			output.Fatal("Source and receiving branch must differ.")
		}

		// Resolve source path
		srcCfg, ok := recordForBranch(g, hub, sourceBranch)
		if !ok {
			output.Fatal("Branch '%s' not found in hub.", sourceBranch)
		}
		srcPath := config.ResolveWorktreePath(srcCfg.Path, hubPath)

		// Resolve receiving branch path
		intoCfg, ok := recordForBranch(g, hub, intoBranch)
		if !ok {
			output.Fatal("Branch '%s' not found in hub.", intoBranch)
		}
		intoPath := config.ResolveWorktreePath(intoCfg.Path, hubPath)

		// Guard: for 2-arg form, cannot be inside source worktree when merging/removing it.
		// (1-arg form requires being inside the source worktree to infer it.)
		if len(args) == 2 {
			if why := keepForCwd(cwd, srcPath, "you are currently inside its worktree"); why != "" {
				output.Fatal("Cannot merge branch '%s': %s. Change to a different worktree first.", sourceBranch, why)
			}
		}

		// Guard: source worktree must be clean before merge
		srcStatus, err := g.GetStatus(srcPath)
		if err != nil {
			output.Warn("Could not check source worktree status: %v", err)
		} else if !srcStatus.Clean {
			output.Fatal("Source worktree '%s' has uncommitted changes. Commit or stash them first.", sourceBranch)
		}

		dryRun, _ := cmd.Flags().GetBool("dry-run")

		// Before the merge: a source worktree that cannot be removed for
		// what it holds is refused with nothing merged.
		if err := registeredRemovalInside(fs, g, intoPath, srcPath); err != nil {
			what := fmt.Sprintf("merge '%s' into '%s'", sourceBranch, intoBranch)
			if dryRun {
				refuseDryRun(what, err)
			}
			output.Fatal("Cannot %s: %v", what, err)
		}

		// Everything below writes; the preview stops here.
		if dryRun {
			emitMergeResult(cmd, previewMerge(g, mergePlan{
				fs:           fs,
				hubPath:      hubPath,
				source:       sourceBranch,
				into:         intoBranch,
				sourcePath:   srcPath,
				intoPath:     intoPath,
				noFF:         noFF,
				deleteRemote: deleteRemote,
			}))
			return
		}

		repoID := repoid.For(hubPath, hub.Config.Repo)

		// Perform merge: run `git merge` inside the receiving branch's worktree
		mergeArgs := []string{"merge"}
		if noFF {
			mergeArgs = append(mergeArgs, "--no-ff")
		}
		mergeArgs = append(mergeArgs, sourceBranch)

		output.Info("Merging '%s' -> '%s'...", sourceBranch, intoBranch)
		before := revParse(g, intoPath, "HEAD")
		if _, err := g.RunInDir(intoPath, "git", mergeArgs...); err != nil {
			output.Fatal("Merge failed: %v", err)
		}
		res := mergeResult{Source: sourceBranch, Into: intoBranch, Commit: revParse(g, intoPath, "HEAD")}
		res.Result = mergeOutcome(g, intoPath, before, res.Commit)

		output.Info("Merge successful.")

		// Determine base path for git worktree remove (use receiving branch path)
		basePath := intoPath

		// Remove the source worktree. Only `git worktree remove` deletes
		// its files; when that cannot happen, the merge stands but the
		// worktree, its hop.json entry and its branch stay.
		output.Info("Removing worktree directory: %s", srcPath)
		if err := removeWorktreeFiles(fs, g, basePath, srcPath); err != nil {
			output.Fatal("Merged '%s' into '%s', but did not remove its worktree: %v", sourceBranch, intoBranch, err)
		}
		res.SourceRemoved = true

		// Remove source branch from hub config
		if err := hub.RemoveBranch(sourceBranch); err != nil {
			output.Fatal("Failed to remove branch from hub config: %v", err)
		}

		// Delete the source branch locally, and on origin when asked.
		res.BranchDeleted, res.RemoteDeleted = deleteMergedSourceBranch(g, basePath, sourceBranch, deleteRemote)

		// Prune stale hopspace data
		hopspacePath := hop.ResolveHopspacePath(hubPath, hub.Config.Repo)
		if hopspace, err := hop.LoadHopspace(fs, hopspacePath); err == nil {
			hopspace.UnregisterBranch(hubPath, sourceBranch, srcPath)
		}
		if err := hop.NewCleanupManager(fs, g).PruneWorktrees(hubPath); err != nil {
			output.Warn("Failed to prune worktrees: %v", err)
		}

		// Update global state
		if err := state.Update(fs, func(st *state.State) error {
			return st.RemoveWorktreeAt(repoID, srcPath)
		}); err != nil {
			output.Warn("Failed to update state: %v", err)
		}

		// Symlink "current" → receiving branch worktree
		if err := hop.UpdateCurrentSymlink(fs, hubPath, intoPath); err != nil {
			output.Warn("Failed to update current symlink: %v", err)
		} else {
			output.Info("Symlinked 'current' -> %s", intoPath)
		}

		// Emit worktree.merged event.
		_ = cli.EventBus.Publish(context.Background(), bus.NewEvent(
			events.WorktreeMerged, events.Source,
			events.WorktreeEvent{
				Path:         srcPath,
				Branch:       sourceBranch,
				HopspacePath: hopspacePath,
				RepoPath:     hubPath,
			},
		))

		output.Success("Merged '%s' into '%s' and cleaned up source worktree.", sourceBranch, intoBranch)
		emitMergeResult(cmd, res)
	},
}

// resolveMergeDeleteRemote decides whether merge should delete the
// source branch on origin.
//
// A merge happens either locally or on the remote; everything after it
// is syncing. So once a merged branch has been pushed, deleting it on
// origin is the natural completion of the operation — but git treats
// remote deletion as a separate destructive act, so hop keeps it
// opt-in rather than implicit.
//
// Precedence: an explicitly-typed --delete-remote/--delete-remote=false
// always wins, because a flag the user typed is a decision about this
// invocation. Otherwise hop.merge.deleteRemote supplies the default,
// letting a user who always wants the sync configure it once. With
// neither set, merge stays local and never contacts the network.
func resolveMergeDeleteRemote(flagValue, flagSet bool, gc *config.GitConfig) bool {
	if flagSet {
		return flagValue
	}
	if gc == nil {
		return false
	}
	return gc.GetBoolOrDefault(config.KeyMergeDeleteRemote)
}

// deleteMergedSourceBranch removes the merged source branch, locally
// and — when deleteRemote is set — on origin.
//
// deleteRemote gates every origin-touching call. When false, cleanup is
// fully local: no `git ls-remote` probe, no `git push --delete`.
// Probing origin unconditionally makes the command hang whenever origin
// is unreachable, slow, or credential-gated, and it does so *after* the
// local merge already succeeded — the worst moment to stall. When the
// probe and push do run, `internal/git` bounds them with
// hop.remote.timeout.
//
// Failures are warnings, not errors: the merge itself has already
// landed, so a failed branch cleanup must not be reported as a failed
// merge. It reports which of the two deletions happened.
func deleteMergedSourceBranch(g git.GitInterface, basePath, sourceBranch string, deleteRemote bool) (local, remote bool) {
	if err := g.DeleteLocalBranch(basePath, sourceBranch); err != nil {
		output.Warn("Failed to delete local branch '%s': %v", sourceBranch, err)
	} else {
		local = true
	}

	if !deleteRemote {
		return local, false
	}

	if g.HasRemoteBranch(basePath, sourceBranch) {
		if err := g.DeleteRemoteBranch(basePath, sourceBranch); err != nil {
			output.Warn("Failed to delete remote branch '%s': %v", sourceBranch, err)
		} else {
			remote = true
		}
	}
	return local, remote
}

func init() {
	cli.RootCmd.AddCommand(mergeCmd)
	mergeCmd.Flags().Bool("no-ff", false, "Create a merge commit even when fast-forward is possible")
	mergeCmd.Flags().Bool("delete-remote", false, "Also delete the source branch on origin; without it merge stays local and never contacts the network (default via hop.merge.deleteRemote)")
	mergeCmd.ValidArgsFunction = completeBranchNames
}
