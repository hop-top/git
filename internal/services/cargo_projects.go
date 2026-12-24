// cargo_projects.go finds the Cargo projects of a worktree below its root
// (rs/, sdk/rs/) and clones the target/ of each as cargo_target.go does
// that of the root.
package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/afero"
	"hop.top/git/internal/state"
)

// cargoIgnoredDirs name folders whose Cargo.lock belongs to no project
// anyone builds there: test data, examples, vendored crates and build
// output.
var cargoIgnoredDirs = map[string]bool{
	"testdata":     true,
	"fixtures":     true,
	"__fixtures__": true,
	"examples":     true,
	"vendor":       true,
	"target":       true,
}

// CargoProjectDirs are the folders below the root, sorted and
// slash-separated, holding a Cargo.lock among the tracked paths, less
// those inside a cargoIgnoredDirs folder.
func CargoProjectDirs(tracked []string) []string {
	var dirs []string
	for _, file := range tracked {
		dir, name := path.Split(file)
		dir = path.Clean(dir)
		if name != "Cargo.lock" || dir == "." {
			continue
		}
		if slices.ContainsFunc(strings.Split(dir, "/"), func(s string) bool { return cargoIgnoredDirs[s] }) {
			continue
		}
		dirs = append(dirs, dir)
	}
	slices.Sort(dirs)
	return dirs
}

// TrackedCargoProjects are the CargoProjectDirs of what git tracks in
// worktree. The disk is not walked.
func TrackedCargoProjects(g StatusRunner, worktree string) ([]string, error) {
	out, err := g.RunInDir(worktree, "git", "ls-files", "-z", "--", ":(glob)**/Cargo.lock")
	if err != nil {
		return nil, fmt.Errorf("failed to list Cargo.lock files: %w", err)
	}
	// A lock file left in a workspace member is one no build there uses.
	return slices.DeleteFunc(CargoProjectDirs(strings.Split(out, "\x00")), func(dir string) bool {
		return isCargoWorkspaceMember(worktree, dir)
	}), nil
}

// cargoWorkspace is the [workspace] table of a Cargo.toml, nil without one
// or without a manifest that can be read.
func cargoWorkspace(dir string) *cargoWorkspaceTable {
	var manifest struct {
		Workspace *cargoWorkspaceTable `toml:"workspace"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "Cargo.toml"))
	if err != nil || toml.Unmarshal(data, &manifest) != nil {
		return nil
	}
	return manifest.Workspace
}

type cargoWorkspaceTable struct {
	Members []string `toml:"members"`
	Exclude []string `toml:"exclude"`
}

// isCargoWorkspaceMember reports whether the nearest workspace above dir,
// within worktree, lists dir as a member, so that Cargo builds it in that
// workspace's target/. A folder that is a workspace of its own is none, and
// members Cargo only finds through path dependencies are not seen.
func isCargoWorkspaceMember(worktree, dir string) bool {
	if cargoWorkspace(filepath.Join(worktree, dir)) != nil {
		return false
	}
	for up := path.Dir(dir); ; up = path.Dir(up) {
		if ws := cargoWorkspace(filepath.Join(worktree, up)); ws != nil {
			rel := strings.TrimPrefix(dir, up+"/")
			excluded := slices.ContainsFunc(ws.Exclude, func(e string) bool {
				e = path.Clean(e)
				return rel == e || strings.HasPrefix(rel, e+"/")
			})
			return !excluded && slices.ContainsFunc(ws.Members, func(pattern string) bool {
				ok, err := path.Match(path.Clean(pattern), rel)
				return ok && err == nil
			})
		}
		if up == "." {
			return false
		}
	}
}

// CargoProjectResult is what was done for one project.
type CargoProjectResult struct {
	// Project is the project's folder, "" for the worktree root.
	Project string
	CargoTargetResult
	Err error
}

// CloneCargoTargets runs CloneCargoTarget for the root of the worktree
// req.Dest and then for each of dirs, each project with its own source,
// and hands each result to report as soon as that project is done. A
// project that is silent (no Cargo.toml) has no result, nor has one an
// interrupt cut short, and none is tried once ctx is cancelled.
//
// Only req.Project changes between them: the worktrees stay worktree
// roots, which the fork refusal and the search for paths of the source
// worktree rely on.
func CloneCargoTargets(ctx context.Context, req CargoTargetRequest, dirs []string, report func(CargoProjectResult)) {
	for _, dir := range append([]string{""}, dirs...) {
		if ctx.Err() != nil {
			return
		}
		req.Project = dir
		res, err := CloneCargoTarget(ctx, req)
		if res.Source == "" && res.Skipped == "" && err == nil || errors.Is(err, context.Canceled) {
			continue
		}
		report(CargoProjectResult{Project: dir, CargoTargetResult: res, Err: err})
	}
}

// cargoProjectInPlace reports whether project is a folder of worktree
// itself. Reached through a link it is some other folder, whose build
// output may be another worktree's, a fork's included.
func cargoProjectInPlace(worktree, project string) bool {
	return project == "" ||
		state.ResolvePath(filepath.Join(worktree, project)) == filepath.Join(state.ResolvePath(worktree), project)
}

// cargoTagOwner is what Cargo writes of itself in its CACHEDIR.TAG; the
// signature above it is shared by every tool's cache folder.
const cargoTagOwner = "created by cargo"

// isCargoBuild reports whether dir is a target/ Cargo made. A link named
// target is not one: it is copied as the link the user made. No Cargo.toml
// is asked for: a branch switch can leave target/ without one.
func isCargoBuild(fs afero.Fs, dir string) bool {
	if filepath.Base(dir) != "target" {
		return false
	}
	if info, err := lstat(fs, dir); err != nil || !info.IsDir() {
		return false
	}
	tag, err := afero.ReadFile(fs, filepath.Join(dir, "CACHEDIR.TAG"))
	return err == nil && strings.HasPrefix(string(tag), cargoCacheTag) &&
		strings.Contains(string(tag), cargoTagOwner)
}
