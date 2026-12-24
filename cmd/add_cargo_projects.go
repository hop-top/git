package cmd

import (
	"path"
	"path/filepath"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/output"
	"hop.top/git/internal/services"
)

// cargoProjects are the Cargo projects below the root of the new
// worktree. Where they cannot be listed, add warns and keeps to the root.
func cargoProjects(worktreePath string) []string {
	dirs, err := services.TrackedCargoProjects(git.New(), worktreePath)
	if err != nil {
		output.Warn("could not look for Rust projects below the root: %v", err)
	}
	return dirs
}

// cargoTargetName is what add calls the target/ of the project in dir, ""
// for the root.
func cargoTargetName(dir string) string {
	return path.Join(dir, "target") + "/"
}

// reportCargoTarget prints what was done for one project.
func reportCargoTarget(r services.CargoProjectResult) {
	if r.Err != nil {
		output.Warn("could not clone %s: %v", cargoTargetName(r.Project), r.Err)
		return
	}
	for _, line := range cargoTargetLines(r.Project, r.CargoTargetResult) {
		output.Info("%s", line)
	}
}

// previewCargoProjects lists, for a dry run, the projects below the root
// of the worktree add forks from.
func previewCargoProjects(fs afero.Fs, source string) {
	dirs, err := services.TrackedCargoProjects(git.New(), source)
	if err != nil {
		// The real run lists what it checks out.
		output.Debug("cannot list the Rust projects of %s: %v", source, err)
		return
	}
	for _, dir := range dirs {
		if ok, _ := afero.Exists(fs, filepath.Join(source, dir, "Cargo.toml")); ok {
			output.Info("[dry-run] Would clone %s from a worktree with the same %s, when one qualifies (%s)",
				cargoTargetName(dir), path.Join(dir, "Cargo.lock"), config.KeyAddCloneCargoTarget)
		}
	}
}
