package cmd

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

// hubRemovalInside refuses the removal of the hub at hubPath when what it
// deletes holds another hub or worktree: the hub directory, the worktrees
// hop.json records elsewhere, and the data-home hopspace when it goes too.
// It changes nothing.
func hubRemovalInside(fs afero.Fs, g git.GitInterface, hub *hop.Hub, hubPath string, deleteVolumes bool) error {
	st, stErr := state.LoadState(fs)
	gone := removedHubAt(fs, st, hub, hubPath)
	ref := hop.RepoRefFor(hubPath, hub.Config.Repo)
	own := hop.GitCommonDir(fs, hubPath)
	trees := hop.WorktreeGitDirs(fs, own)
	// A hub that is a repository's main working tree.
	if _, err := fs.Stat(filepath.Join(hubPath, ".git")); err == nil {
		trees[hubPath] = own
	}

	scan := hop.InsideScan{
		Roots:   []string{hubPath},
		Self:    []string{hubPath},
		OwnRepo: own,
		Trees:   trees,
		Skip:    []string{filepath.Join(hop.LegacyRepairDir(hubPath), "backups")},
		Stores:  []string{filepath.Join(hubPath, "deps")},
	}
	for _, name := range slices.Sorted(maps.Keys(hub.Config.Branches)) {
		path := config.ResolveWorktreePath(hub.Config.Branches[name].Path, hubPath)
		if !isWithinPath(path, hubPath) {
			scan.Roots = append(scan.Roots, path)
		}
	}

	d := dataHomeHopspaceFor(fs, st, stErr, hub, gone)
	scan.Self = append(scan.Self, d.path)
	scan.Stores = append(scan.Stores, filepath.Join(d.path, "deps"))
	if d.remove() {
		scan.Roots = append(scan.Roots, d.path)
	}

	// Volume data that is kept is moved aside, not deleted.
	if !deleteVolumes {
		scan.Kept = newVolumeMove(fs, hubPath, hubPath, ref, "", false).paths
		if d.remove() {
			scan.Kept = append(scan.Kept, newVolumeMove(fs, d.path, d.path, ref, "", false).paths...)
		}
	}

	if st != nil {
		for _, e := range allHubEntries(st) {
			scan.Recorded = append(scan.Recorded, e.hub.Path)
		}
	}
	if hs, err := hop.LoadHopspace(fs, d.path); err == nil {
		for _, rec := range hs.Config.Branches {
			scan.Recorded = append(scan.Recorded, rec.Hub)
		}
	}
	scan.Recorded = slices.DeleteFunc(scan.Recorded, gone.is)

	return insideError(fmt.Sprintf("hub '%s'", hubPath), scan.Find(fs, g))
}

// worktreeRemovalInside refuses the removal of the worktree at path when
// it holds another hub or worktree: git worktree remove deletes both, an
// ignored one without a word. basePath is in the repository that removes it.
func worktreeRemovalInside(fs afero.Fs, g git.GitInterface, basePath, path string) error {
	// git removes the directory it registered, a link's target included.
	root := path
	if info, err := lstat(fs, path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		root = state.ResolvePath(path)
	}
	scan := hop.InsideScan{
		Roots: []string{root},
		Self:  []string{root},
		Trees: hop.WorktreeGitDirs(fs, hop.GitCommonDir(fs, basePath)),
	}
	return insideError(fmt.Sprintf("the worktree at '%s'", path), scan.Find(fs, g))
}

// insideError names everything found, or is nil when nothing was.
func insideError(what string, found []hop.Inside) error {
	if len(found) == 0 {
		return nil
	}
	lines := make([]string, 0, len(found))
	for _, in := range found {
		switch in.Kind {
		case hop.InsideHub:
			lines = append(lines, "another hub: "+in.Path)
		case hop.InsideRepository:
			lines = append(lines, "a bare repository with worktrees: "+in.Path)
		case hop.InsideWorktree:
			lines = append(lines, fmt.Sprintf("a worktree of %s: %s", in.Repo, in.Path))
		case hop.InsideUnreadable:
			lines = append(lines, fmt.Sprintf("cannot be read: %s (%v)", in.Path, in.Err))
		}
	}
	return fmt.Errorf("removing %s would also delete what must not go with it, so nothing is deleted:\n  %s\n"+
		"hint: remove each first ('git hop remove <hub>', 'git worktree remove <worktree>'),\n"+
		"or move it out ('git worktree move' for a worktree), then try again\n"+
		"hint: a moved hub needs 'git worktree repair <worktree>...' run in it, and its\n"+
		"new worktree paths in its hop.json", what, strings.Join(lines, "\n  "))
}
