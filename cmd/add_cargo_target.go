package cmd

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/reflink"
	"hop.top/git/internal/services"
)

// cloneCargoTarget gives the new worktree a copy-on-write clone of another
// worktree's Cargo target/ when hop.add.cloneCargoTarget is set. base is
// the worktree the new one forks from. A failure only warns; an interrupt
// ends add once the partial clone is removed.
func cloneCargoTarget(g git.GitInterface, hub *hop.Hub, worktreePath, base, defaultBranch string, gc *config.GitConfig) {
	if !gc.GetBoolOrDefault(config.KeyAddCloneCargoTarget) {
		return
	}
	var (
		res services.CargoTargetResult
		err error
	)
	sig := services.Interruptible(func(ctx context.Context) {
		res, err = services.CloneCargoTarget(ctx, services.CargoTargetRequest{
			Dest:          worktreePath,
			Preferred:     base,
			DefaultBranch: defaultBranch,
			Siblings:      slices.Sorted(maps.Values(hub.WorktreePaths())),
			UseSiblings:   gc.GetBoolOrDefault(config.KeyAddCloneCargoTargetSiblings),
			Forks:         forkWorktrees(hub),
			Git:           g,
			Clone:         reflink.File,
			Getenv:        os.Getenv,
		})
	})
	if sig != nil {
		if s, ok := sig.(syscall.Signal); ok {
			os.Exit(128 + int(s))
		}
		os.Exit(1)
	}
	switch {
	case err != nil:
		output.Warn("could not clone target/: %v", err)
	case res.Source != "":
		output.Info("Cloned target/ from %s (copy-on-write)", res.Source)
		if len(res.Rebuild) > 0 {
			output.Info("Left out of it, to build again here, what recorded paths of that worktree: %s", strings.Join(res.Rebuild, ", "))
		}
	case res.Skipped != "":
		output.Info("Did not clone target/: %s", res.Skipped)
	}
}

// forkWorktrees are the hub's worktrees holding a fork's branch.
func forkWorktrees(hub *hop.Hub) []string {
	paths := hub.WorktreePaths()
	var forks []string
	for name, b := range hub.Config.Branches {
		if b.Fork != nil {
			forks = append(forks, paths[name])
		}
	}
	return forks
}

// previewCargoTarget is the dry-run line for cloneCargoTarget. source is
// the worktree add forks from: without a Cargo.toml there, the project is
// taken not to be one Cargo builds.
func previewCargoTarget(fs afero.Fs, source string, gc *config.GitConfig) {
	if source == "" || !gc.GetBoolOrDefault(config.KeyAddCloneCargoTarget) {
		return
	}
	if ok, _ := afero.Exists(fs, filepath.Join(source, "Cargo.toml")); ok {
		output.Info("[dry-run] Would clone target/ from a worktree with the same Cargo.lock, when one qualifies (%s)",
			config.KeyAddCloneCargoTarget)
	}
}
