package cmd

import (
	"context"
	"fmt"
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
// worktree's Cargo target/, for each of its projects, when
// hop.add.cloneCargoTarget is set. base is
// the worktree the new one forks from. A failure only warns; an interrupt
// ends add once the partial clone is removed.
func cloneCargoTarget(g git.GitInterface, hub *hop.Hub, worktreePath, base, defaultBranch string, gc *config.GitConfig) {
	if !gc.GetBoolOrDefault(config.KeyAddCloneCargoTarget) {
		return
	}
	dirs := cargoProjects(worktreePath)
	sig := services.Interruptible(func(ctx context.Context) {
		services.CloneCargoTargets(ctx, services.CargoTargetRequest{
			Dest:          worktreePath,
			Preferred:     base,
			DefaultBranch: defaultBranch,
			Siblings:      slices.Sorted(maps.Values(hub.WorktreePaths())),
			UseSiblings:   gc.GetBoolOrDefault(config.KeyAddCloneCargoTargetSiblings),
			Forks:         forkWorktrees(hub),
			Git:           g,
			Clone:         reflink.File,
			Getenv:        os.Getenv,
		}, dirs, reportCargoTarget)
	})
	if sig != nil {
		if s, ok := sig.(syscall.Signal); ok {
			os.Exit(128 + int(s))
		}
		os.Exit(1)
	}
}

// cargoTargetLines is what add says about res, the result for the project
// in the folder dir, "" for the worktree root.
func cargoTargetLines(dir string, res services.CargoTargetResult) []string {
	name := cargoTargetName(dir)
	switch {
	case res.Source != "":
		lines := []string{fmt.Sprintf("Cloned %s from %s (copy-on-write)", name, res.Source)}
		if len(res.Rebuild) > 0 {
			lines = append(lines, "Left out of it, to build again here, what recorded paths of that worktree: "+
				unitPackages(res.Rebuild))
		}
		return lines
	case res.Skipped != "":
		return []string{"Did not clone " + name + ": " + res.Skipped}
	}
	return nil
}

// namedPackages is how many packages the left-out line names.
const namedPackages = 5

// unitPackages names the packages of units (<package>-<hash>), each once,
// the first few by name and the rest by their number.
func unitPackages(units []string) string {
	var names []string
	for _, unit := range units {
		if i := strings.LastIndexByte(unit, '-'); i > 0 {
			unit = unit[:i]
		}
		names = append(names, unit)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if more := len(names) - namedPackages; more > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:namedPackages], ", "), more)
	}
	return strings.Join(names, ", ")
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

// previewCargoTarget is the dry-run lines for cloneCargoTarget, one per
// project. source is the worktree add forks from: what has no Cargo.toml
// there is taken not to be something Cargo builds.
func previewCargoTarget(fs afero.Fs, source string, gc *config.GitConfig) {
	if source == "" || !gc.GetBoolOrDefault(config.KeyAddCloneCargoTarget) {
		return
	}
	if ok, _ := afero.Exists(fs, filepath.Join(source, "Cargo.toml")); ok {
		output.Info("[dry-run] Would clone target/ from a worktree with the same Cargo.lock, when one qualifies (%s)",
			config.KeyAddCloneCargoTarget)
	}
	previewCargoProjects(fs, source)
}
