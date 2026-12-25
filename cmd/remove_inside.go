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
		// Where the removal deletes it: through a linked directory
		// above it, not through a link it is itself.
		path := config.ResolveWorktreePath(hub.Config.Branches[name].Path, hubPath)
		at := filepath.Join(state.ResolvePath(filepath.Dir(path)), filepath.Base(path))
		if !hop.IsWithin(fs, at, hubPath) {
			scan.Roots = append(scan.Roots, path)
		}
	}

	d := dataHomeHopspaceFor(fs, st, stErr, hub, gone)
	scan.Self = append(scan.Self, d.path)
	scan.Stores = append(scan.Stores, filepath.Join(d.path, "deps"))
	switch {
	case d.remove():
		scan.Roots = append(scan.Roots, d.path)
	case deleteVolumes && d.ofHub:
		if dir := hubVolumesIn(fs, d.path, hubPath); dir != "" {
			scan.Roots = append(scan.Roots, dir)
		}
	}

	// Volume data that is kept is moved aside, not deleted.
	if !deleteVolumes {
		scan.Kept = newVolumeMove(fs, hubPath, hubPath, ref, "", false).paths
		if d.remove() {
			scan.Kept = append(scan.Kept, newVolumeMove(fs, d.path, d.path, ref, "", false).paths...)
		}
	}

	scan.Recorded = slices.DeleteFunc(recordedHubs(fs, st, d.path), gone.is)

	return insideError(fmt.Sprintf("hub '%s'", hubPath), scan.Find(fs, g))
}

// worktreeRemovalInside refuses the removal of the worktree at path when
// it holds another hub or worktree: git worktree remove deletes both, an
// ignored one without a word. basePath is in the repository that removes it.
func worktreeRemovalInside(fs afero.Fs, g git.GitInterface, basePath, path string) error {
	st, _ := state.LoadState(fs)
	hopspace := ""
	if hubPath, err := hop.FindHub(fs, basePath); err == nil {
		if hub, err := hop.LoadHub(fs, hubPath); err == nil {
			hopspace = hop.ResolveHopspacePath(hubPath, hub.Config.Repo)
		}
	}
	// git removes the directory it registered, a link's target included.
	root := path
	if info, err := lstat(fs, path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		root = state.ResolvePath(path)
	}
	trees := hop.WorktreeGitDirs(fs, hop.GitCommonDir(fs, basePath))
	roots := []string{root}
	// Its git directory goes too, the repositories of its submodules in it.
	for tree, gitDir := range trees {
		if hop.SameFile(fs, tree, root) {
			roots = append(roots, gitDir)
		}
	}
	scan := hop.InsideScan{
		Roots: roots,
		Self:  []string{root},
		Trees: trees,

		Recorded: recordedHubs(fs, st, hopspace),
	}
	return insideError(fmt.Sprintf("the worktree at '%s'", path), scan.Find(fs, g))
}

// recordedHubs are the hub paths state (nil when unreadable) and the
// hopspace at hopspacePath ("" for none) record.
func recordedHubs(fs afero.Fs, st *state.State, hopspacePath string) []string {
	var hubs []string
	if st != nil {
		for _, e := range allHubEntries(st) {
			hubs = append(hubs, e.hub.Path)
		}
	}
	if hopspacePath == "" {
		return hubs
	}
	if hs, err := hop.LoadHopspace(fs, hopspacePath); err == nil {
		for _, rec := range hs.Config.Branches {
			hubs = append(hubs, rec.Hub)
		}
	}
	return hubs
}

// The hints of insideError, by what was found.
const (
	insideHubHint = "hint: remove a hub ('git hop remove <hub>') or move it out; a moved one needs\n" +
		"'git worktree repair <worktree>...' run in it, and its new worktree paths in\n" +
		"its hop.json and, for a --global hub, the hopspace's"
	insideHubConfigHint = "hint: a hop.json that reads as a hub's may be no more than a project's file: move\n" +
		"its folder out of the directory, or delete the file or what holds it\n" +
		"('git submodule deinit <submodule>' for a submodule)"
	insideLostHint = "hint: repair it ('git worktree repair <worktree>', run in its repository). When it\n" +
		"cannot be repaired (the repository, or its record of this worktree, is gone),\n" +
		"delete that .git file"
	insideRecordedHint   = "hint: move what is left of a recorded hub out of the directory, or delete it"
	insideRepositoryHint = "hint: remove the worktrees of a repository ('git -C <repository> worktree remove\n" +
		"<worktree>', or 'worktree prune' for deleted ones), or move it out and run\n" +
		"'git worktree repair' in it"
	insideWorktreeHint = "hint: remove a worktree ('git -C <repository> worktree remove <worktree>') or\n" +
		"move it out ('git worktree move'); one moved by hand needs\n" +
		"'git -C <repository> worktree repair <worktree>' first"
	insideUnreadableHint = "hint: make what cannot be read readable, or delete it"
)

// insideError names everything found, or is nil when nothing was.
func insideError(what string, found []hop.Inside) error {
	if len(found) == 0 {
		return nil
	}
	lines := make([]string, 0, len(found))
	var hints []string
	for _, in := range found {
		var line, hint string
		switch in.Kind {
		case hop.InsideHub:
			line, hint = "another hub: "+in.Path, insideHubHint
		case hop.InsideHubConfig:
			line, hint = "a hop.json that reads as a hub's: "+in.Path, insideHubConfigHint
		case hop.InsideLostWorktree:
			line, hint = fmt.Sprintf("a worktree whose git directory is missing (%s): %s", in.Repo, in.Path), insideLostHint
		case hop.InsideRecordedHub:
			line, hint = "a hub state.json or the hopspace records, with remains of one there: "+in.Path, insideRecordedHint
		case hop.InsideRepository:
			line, hint = "a repository with worktrees: "+in.Path, insideRepositoryHint
		case hop.InsideWorktree:
			line, hint = fmt.Sprintf("a worktree of %s: %s", in.Repo, in.Path), insideWorktreeHint
		case hop.InsideUnreadable:
			line, hint = fmt.Sprintf("cannot be read: %s (%v)", in.Path, in.Err), insideUnreadableHint
		}
		lines = append(lines, line)
		if !slices.Contains(hints, hint) {
			hints = append(hints, hint)
		}
	}
	return fmt.Errorf("removing %s would also delete what must not go with it, so nothing is deleted:\n  %s\n%s",
		what, strings.Join(lines, "\n  "), strings.Join(hints, "\n"))
}
