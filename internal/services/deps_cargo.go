package services

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"hop.top/git/internal/hop"
)

// Cargo's target/ is the build output of one worktree, not an install. The
// built-in cargo command, cargo fetch, fills Cargo's own source cache and
// never writes it, so there is nothing to put in the store or link, and a
// target/ on disk is the user's to keep.

// IssueSharedBuildDir marks a target/ linked into a deps store, as an
// earlier release could leave it: every worktree linked there builds into
// one folder. --fix removes the link, never the folder it leads to.
const IssueSharedBuildDir IssueType = "shared_build_dir"

// isCargoBuildDir reports whether pm is cargo with its DepsDir at Cargo's
// build directory. A cargo entry configured with another DepsDir (cargo
// vendor) is shared through the store like any other.
func isCargoBuildDir(pm PackageManager) bool {
	return pm.Name == "cargo" && pm.DepsDir == "target"
}

// runCargoFetch runs pm's command in the worktree, to warm Cargo's cache.
// Best effort, like the Go module download: the cache is regenerable and a
// build fetches what is missing.
func runCargoFetch(pm PackageManager, worktreePath string) {
	if len(pm.InstallCmd) == 0 {
		return
	}
	cmd := exec.Command(pm.InstallCmd[0], pm.InstallCmd[1:]...)
	cmd.Dir = worktreePath
	_ = cmd.Run()
}

// auditCargoTarget reports a target/ linked into a deps store. Any other
// target/, a link of the user's own included, is left unremarked.
func (m *DepsManager) auditCargoTarget(branch, worktreePath string, pm PackageManager) (Issue, bool) {
	link := filepath.Join(worktreePath, pm.DepsDir)
	to, ok := readSymlink(m.fs, link)
	if !ok {
		return Issue{}, false
	}
	if !filepath.IsAbs(to) {
		to = filepath.Join(filepath.Dir(link), to)
	}
	if !m.isStoreInstallPath(to) {
		return Issue{}, false
	}
	return Issue{Type: IssueSharedBuildDir, WorktreePath: worktreePath, Branch: branch, PM: pm, SymlinkTarget: to}, true
}

// isStoreInstallPath reports whether path is named as an install of a
// git-hop deps store is, deps/<hash>/target or deps/target.<hash>, below
// this hopspace's store or the data home.
func (m *DepsManager) isStoreInstallPath(path string) bool {
	parent := filepath.Dir(path)
	current := filepath.Base(path) == "target" && filepath.Base(filepath.Dir(parent)) == "deps"
	flat := strings.HasPrefix(filepath.Base(path), "target.") && filepath.Base(parent) == "deps"
	return (current || flat) &&
		(pointsInto(path, DepsStorePath(m.RepoPath)) || pointsInto(path, hop.GetGitHopDataHome()))
}

// unlinkBuildDir removes the link an IssueSharedBuildDir names. What is
// not a link any more is kept.
func (m *DepsManager) unlinkBuildDir(issue Issue) error {
	link := filepath.Join(issue.WorktreePath, issue.PM.DepsDir)
	if _, ok := readSymlink(m.fs, link); !ok {
		return nil
	}
	if err := m.fs.Remove(link); err != nil {
		return fmt.Errorf("failed to remove the link %s: %w", link, err)
	}
	return nil
}
