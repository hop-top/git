package hop

import (
	"encoding/json"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/afero"

	"hop.top/git/internal/git"
	"hop.top/git/internal/state"
)

// InsideKind says what a removal would delete along with what it is asked
// to remove.
type InsideKind int

const (
	// InsideHub is another hub: a folder with a hop.json that makes it
	// one, or one a record names.
	InsideHub InsideKind = iota
	// InsideHubConfig is a folder with a hop.json that reads as a hub's
	// and nothing else to say it is one: it may be a project's file.
	InsideHubConfig
	// InsideRecordedHub is a path a record names as a hub, holding what
	// is left of one.
	InsideRecordedHub
	// InsideRepository is a repository that has worktrees.
	InsideRepository
	// InsideWorktree is a worktree git has registered.
	InsideWorktree
	// InsideLostWorktree is a worktree whose git directory is not where
	// its .git file says: git worktree repair may bring it back.
	InsideLostWorktree
	// InsideUnreadable could not be read: what it holds is unknown.
	InsideUnreadable
)

// Inside is something found in a directory about to be deleted that must
// not go with it.
type Inside struct {
	Path string
	Kind InsideKind
	// Repo is the repository of an InsideWorktree, the missing git dir of
	// an InsideLostWorktree.
	Repo string
	// Err is why an InsideUnreadable could not be read.
	Err error
}

// InsideScan describes a removal, to look through what it would delete.
type InsideScan struct {
	// Roots are the directories deleted. A symlink among them is only a
	// link to the removal, and is not looked through.
	Roots []string
	// Self are the directories removed on purpose, never reported as a
	// hub, repository or worktree themselves: the hub, its hopspace, the
	// worktree.
	Self []string
	// OwnRepo is the git common dir whose worktrees go with the removal,
	// "" when no other worktree does.
	OwnRepo string
	// Skip are directories that hold only copies, repair backups.
	Skip []string
	// Stores are dependency stores: only their direct children are
	// looked at.
	Stores []string
	// Kept are directories in Roots the removal moves or leaves instead
	// of deleting: one that cannot be read is no reason to stop.
	Kept []string
	// Recorded are the hub paths state and hopspace records name.
	Recorded []string
	// Trees maps each working tree of the repository being removed from
	// to its git dir (see WorktreeGitDirs). Only these are asked what
	// git tracks: the config of any other could run a command.
	Trees map[string]string
}

// Find looks through the roots for what must not be deleted with them,
// sorted by path. Symlinks are not followed, git object stores, the Skip
// directories and the contents of the dependency stores are skipped.
func (s InsideScan) Find(fs afero.Fs, g git.GitInterface) []Inside {
	w := &insideWalk{fs: fs, g: g, scan: s, found: map[string]Inside{},
		self: resolvedSet(s.Self), skip: resolvedSet(s.Skip), stores: resolvedSet(s.Stores),
		trees: map[string]*insideTree{}}
	for root, gitDir := range s.Trees {
		at := state.ResolvePath(root)
		w.trees[at] = &insideTree{root: at, gitDir: gitDir}
	}
	for _, root := range s.Roots {
		info, err := lstatIn(fs, root)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			w.unreadable(root, err)
		case info.IsDir():
			w.dir(root, state.ResolvePath(root), nil, false)
		}
	}
	for _, path := range s.Recorded {
		w.recorded(path)
	}
	out := make([]Inside, 0, len(w.found))
	for _, in := range w.found {
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

type insideWalk struct {
	fs    afero.Fs
	g     git.GitInterface
	scan  InsideScan
	found map[string]Inside
	// The scan's Self, Skip and Stores, resolved once: resolving costs a
	// stat per path element, too much to repeat in every directory.
	self, skip, stores map[string]bool
	// The scan's Trees by resolved root.
	trees map[string]*insideTree
}

// insideTree is a working tree git may be asked about.
type insideTree struct{ root, gitDir string }

func resolvedSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[state.ResolvePath(p)] = true
	}
	return set
}

// add keeps the first thing found at a path.
func (w *insideWalk) add(in Inside) {
	key := state.ResolvePath(in.Path)
	if _, ok := w.found[key]; !ok {
		w.found[key] = in
	}
}

func (w *insideWalk) unreadable(path string, err error) {
	at := state.ResolvePath(path)
	for _, kept := range w.scan.Kept {
		if within(at, state.ResolvePath(kept)) {
			return
		}
	}
	w.add(Inside{Path: path, Kind: InsideUnreadable, Err: err})
}

// dir looks at the directory path (real, resolved) and what is below it.
// tree is the working tree it is in, nil when in none; shallow, that
// nothing below is looked at.
func (w *insideWalk) dir(path, real string, tree *insideTree, shallow bool) {
	entries, err := readDirIn(w.fs, path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.unreadable(path, err)
		}
		return
	}
	names := make(map[string]os.FileMode, len(entries))
	for _, e := range entries {
		names[e.name] = e.mode
	}

	dotGit, hasDotGit := names[".git"]
	if own := w.treeAt(path, real, hasDotGit); own != nil {
		tree = own
	}
	bare := isGitDirListing(names)
	self := w.self[real]

	if !self {
		w.judge(path, real, names, bare, tree)
	}
	if hasDotGit && dotGit.IsRegular() && !self {
		w.linked(path)
	}

	store := w.stores[real]
	for _, e := range entries {
		child := filepath.Join(path, e.name)
		switch {
		case !e.mode.IsDir():
		case e.name == ".git":
			// The repository of a clone or a hub: only its worktrees
			// matter here.
			if !self {
				w.repository(path, child)
			}
			// It holds repositories of its own: submodules', the
			// worktrees' submodules'.
			// Only as a real directory: of a link, only the link goes.
			for _, held := range []string{"modules", "worktrees"} {
				at := filepath.Join(child, held)
				if info, err := lstatIn(w.fs, at); err == nil && info.IsDir() {
					w.dir(at, filepath.Join(real, e.name, held), nil, false)
				}
			}
		case bare && e.name == "objects":
		case shallow:
		default:
			// Links are not followed, so this is resolved too.
			if at := filepath.Join(real, e.name); !w.skip[at] {
				w.dir(child, at, tree, store)
			}
		}
	}
}

// treeAt is the working tree rooted at path, or nil. A path spelled in
// another letter case is the same one, so what has a .git is compared as a
// file too.
func (w *insideWalk) treeAt(path, real string, hasDotGit bool) *insideTree {
	if tree, ok := w.trees[real]; ok || !hasDotGit {
		return tree
	}
	for root, tree := range w.trees {
		if SameFile(w.fs, root, path) {
			return &insideTree{root: real, gitDir: tree.gitDir}
		}
	}
	return nil
}

// judge reports path when it is another hub, or a bare repository with
// worktrees.
func (w *insideWalk) judge(path, real string, names map[string]os.FileMode, bare bool, tree *insideTree) {
	dotGit, hasDotGit := names[".git"]

	if _, ok := names["hop.json"]; ok {
		switch {
		case bare:
			w.add(Inside{Path: path, Kind: InsideHub})
		case !(hasDotGit && dotGit.IsDir()) && w.tracked(tree, filepath.Join(real, "hop.json")):
			// A file of the project.
		default:
			// A clone may have a hop.json of its own.
			w.judgeHopJSON(path)
		}
	}
	if bare && filepath.Base(path) != ".git" && !w.tracked(tree, filepath.Join(real, "HEAD")) {
		w.repository(path, path)
	}
}

// hubKind is what a hub-shaped hop.json at path, with no bare repository
// beside it, makes of path: a hub when the records say so.
func (w *insideWalk) hubKind(path string) InsideKind {
	if slices.ContainsFunc(w.scan.Recorded, func(p string) bool { return p != "" && SameFile(w.fs, p, path) }) {
		return InsideHub
	}
	return InsideHubConfig
}

// judgeHopJSON reports path when its hop.json is a hub's, or cannot be
// told apart from one.
func (w *insideWalk) judgeHopJSON(path string) {
	file := filepath.Join(path, "hop.json")
	data, err := afero.ReadFile(w.fs, file)
	if errors.Is(err, os.ErrNotExist) {
		return // a dangling link
	}
	var probe any
	if err == nil {
		err = json.Unmarshal(data, &probe)
	}
	if err != nil {
		w.unreadable(file, err)
		return
	}
	cfg, _ := probe.(map[string]any)
	_, hasRepo := cfg["repo"].(map[string]any)
	if _, hasBranches := cfg["branches"]; hasRepo && hasBranches {
		w.add(Inside{Path: path, Kind: w.hubKind(path)})
	}
}

// repository reports path when the git dir gitDir has worktrees, unless it
// is the one whose worktrees go with the removal.
func (w *insideWalk) repository(path, gitDir string) {
	if w.scan.OwnRepo != "" && SameFile(w.fs, gitDir, w.scan.OwnRepo) {
		return
	}
	admin := filepath.Join(gitDir, "worktrees")
	entries, err := readDirIn(w.fs, admin)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		w.unreadable(admin, err)
	default:
		// Behind a link, only what git records a worktree in is one: the
		// link may lead to anything.
		info, lerr := lstatIn(w.fs, admin)
		linked := lerr == nil && info.Mode()&os.ModeSymlink != 0
		if slices.ContainsFunc(entries, func(e insideEntry) bool {
			if !e.mode.IsDir() || !linked {
				return e.mode.IsDir()
			}
			_, err := w.fs.Stat(filepath.Join(admin, e.name, "gitdir"))
			return err == nil
		}) {
			w.add(Inside{Path: path, Kind: InsideRepository})
		}
	}
}

// linked reports path, whose .git is a file, when it is a worktree git
// has registered of a repository that is not removed here, wherever it was
// registered, or whose git dir is gone from where a worktree's is kept. A
// submodule is not, nor a copy of a worktree that is still there.
func (w *insideWalk) linked(path string) {
	admin, ok := w.gitDirOf(filepath.Join(path, ".git"))
	if !ok {
		return
	}
	if _, err := w.fs.Stat(admin); errors.Is(err, os.ErrNotExist) {
		if filepath.Base(filepath.Dir(admin)) == "worktrees" {
			w.add(Inside{Path: path, Kind: InsideLostWorktree, Repo: admin})
		}
		return
	}
	common, ok := w.pointer(filepath.Join(admin, "commondir"), admin, "")
	if !ok {
		return
	}
	back, ok := w.pointer(filepath.Join(admin, "gitdir"), admin, "")
	if !ok {
		return
	}
	// git names another directory: this is a copy while that one is still
	// this worktree, and the worktree itself, moved by hand, once it is
	// not, whatever has turned up there since.
	if !SameFile(w.fs, back, filepath.Join(path, ".git")) && w.names(back, admin) {
		return
	}
	if w.scan.OwnRepo != "" && SameFile(w.fs, common, w.scan.OwnRepo) {
		return
	}
	// A repository in what is removed is judged where it is.
	for _, root := range w.scan.Roots {
		if IsWithin(w.fs, common, root) {
			return
		}
	}
	w.add(Inside{Path: path, Kind: InsideWorktree, Repo: common})
}

// names reports whether dotGit is a .git file naming the git dir admin.
// Any doubt is no.
func (w *insideWalk) names(dotGit, admin string) bool {
	if info, err := w.fs.Stat(dotGit); err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := afero.ReadFile(w.fs, dotGit)
	if err != nil {
		return false
	}
	dir, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok || dir == "" {
		return false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(dotGit), dir)
	}
	return SameFile(w.fs, dir, admin)
}

// gitDirOf is the directory the .git file dotGit names.
func (w *insideWalk) gitDirOf(dotGit string) (string, bool) {
	return w.pointer(dotGit, filepath.Dir(dotGit), "gitdir: ")
}

// pointer reads the path the git file holds after prefix, relative to
// base. A file that cannot be read is reported.
func (w *insideWalk) pointer(file, base, prefix string) (string, bool) {
	data, err := afero.ReadFile(w.fs, file)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			w.unreadable(file, err)
		}
		return "", false
	}
	line, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if !ok || line == "" {
		return "", false
	}
	if !filepath.IsAbs(line) {
		line = filepath.Join(base, line)
	}
	return line, true
}

// tracked reports whether tree tracks file. git is never run in what is
// looked through, nor left to find a repository there: it is given the
// tree's git dir and working tree. Any doubt is no.
func (w *insideWalk) tracked(tree *insideTree, file string) bool {
	if tree == nil {
		return false
	}
	rel, err := filepath.Rel(tree.root, file)
	if err != nil {
		return false
	}
	// From "/", outside the tree, the path is read from the tree's top.
	_, err = w.g.RunInDir(string(filepath.Separator), "git",
		"--git-dir="+tree.gitDir, "--work-tree="+tree.root,
		"--literal-pathspecs", "-c", "core.fsmonitor=false",
		"ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
	return err == nil
}

// recorded reports the hub a record puts at path, strictly inside a root,
// while something of a hub is left there. The record alone says nothing of
// what is there now: its hop.json, a damaged one too, is judged by the
// walk, and a .git makes no hub of a clone.
func (w *insideWalk) recorded(path string) {
	if path == "" {
		return
	}
	at := state.ResolvePath(path)
	for _, self := range w.scan.Self {
		if SameFile(w.fs, at, self) {
			return
		}
	}
	if !slices.ContainsFunc(w.scan.Roots, func(root string) bool { return IsWithin(w.fs, at, root) }) {
		return
	}
	entries, err := readDirIn(w.fs, at)
	if err != nil {
		return // gone, or the walk has it as unreadable
	}
	dirs := map[string]bool{}
	for _, e := range entries {
		dirs[e.name] = e.mode.IsDir()
	}
	if dirs["hops"] || dirs["objects"] && dirs["refs"] {
		w.add(Inside{Path: path, Kind: InsideRecordedHub})
	}
}

// SameFile reports whether a and b name one file: by path once links are
// resolved, or, both being there, by identity, which also holds for a path
// typed in another letter case where the filesystem ignores it.
func SameFile(fs afero.Fs, a, b string) bool {
	if state.SamePath(a, b) {
		return true
	}
	ai, aerr := fs.Stat(a)
	bi, berr := fs.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// IsWithin reports whether path is dir or below it, as SameFile compares
// them.
func IsWithin(fs afero.Fs, path, dir string) bool {
	for at := state.ResolvePath(path); ; {
		if SameFile(fs, at, dir) {
			return true
		}
		parent := filepath.Dir(at)
		if parent == at {
			return false
		}
		at = parent
	}
}

// isGitDirListing reports whether a directory listing is a git dir's that
// holds a repository: a bare repository, or a .git.
func isGitDirListing(names map[string]os.FileMode) bool {
	head, hasHead := names["HEAD"]
	_, hasObjects := names["objects"]
	_, hasRefs := names["refs"]
	return hasHead && !head.IsDir() && hasObjects && hasRefs
}

// within reports whether path is dir or below it, lexically.
func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// GitCommonDir is the git common dir of the hub at hubPath: the hub
// itself when it is a bare repository, else what its .git is or names.
func GitCommonDir(fs afero.Fs, hubPath string) string {
	dotGit := filepath.Join(hubPath, ".git")
	info, err := fs.Stat(dotGit)
	switch {
	case err != nil:
		return hubPath
	case info.IsDir():
		return dotGit
	}
	w := &insideWalk{fs: fs, found: map[string]Inside{}}
	if dir, ok := w.gitDirOf(dotGit); ok {
		if common, ok := w.pointer(filepath.Join(dir, "commondir"), dir, ""); ok {
			return common
		}
		return dir
	}
	return hubPath
}

// WorktreeGitDirs maps each working tree of the repository whose git
// common dir is common to its git dir, read from the repository's own
// records, not from anything in a working tree.
func WorktreeGitDirs(fs afero.Fs, common string) map[string]string {
	trees := map[string]string{}
	admin := filepath.Join(common, "worktrees")
	entries, err := readDirIn(fs, admin)
	if err != nil {
		return trees
	}
	for _, e := range entries {
		dir := filepath.Join(admin, e.name)
		data, err := afero.ReadFile(fs, filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		dotGit := strings.TrimRight(string(data), "\r\n")
		if dotGit == "" {
			continue
		}
		if !filepath.IsAbs(dotGit) {
			dotGit = filepath.Join(dir, dotGit)
		}
		trees[filepath.Dir(dotGit)] = dir
	}
	return trees
}

// insideEntry is a directory entry and its type, symlinks as such.
type insideEntry struct {
	name string
	mode os.FileMode
}

// readDirIn lists path. It does not stat each entry where the file says
// its type, as afero.ReadDir would: the walk goes through whole worktrees.
func readDirIn(fsys afero.Fs, path string) ([]insideEntry, error) {
	f, err := fsys.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if dir, ok := f.(iofs.ReadDirFile); ok {
		entries, err := dir.ReadDir(-1)
		out := make([]insideEntry, 0, len(entries))
		for _, e := range entries {
			out = append(out, insideEntry{e.Name(), e.Type()})
		}
		return out, err
	}
	infos, err := f.Readdir(-1)
	out := make([]insideEntry, 0, len(infos))
	for _, e := range infos {
		out = append(out, insideEntry{e.Name(), e.Mode().Type()})
	}
	return out, err
}

// lstatIn stats path without following it, where fs can.
func lstatIn(fs afero.Fs, path string) (os.FileInfo, error) {
	if l, ok := fs.(afero.Lstater); ok {
		info, _, err := l.LstatIfPossible(path)
		return info, err
	}
	return fs.Stat(path)
}
