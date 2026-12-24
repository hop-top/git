package services

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/git"
)

// copyNode is one file, symlink or folder to copy. A folder is read once,
// into these, so that what is asked about and what is copied are the same.
type copyNode struct {
	rel      string // worktree-relative, slash-separated
	info     os.FileInfo
	children []*copyNode
	readErr  error // the folder could not be listed
}

// treeScan is what reading a folder finds besides what to copy.
type treeScan struct {
	fs       afero.Fs
	root     string // source worktree
	excluder *IgnoredCopyExcluder
	venvs    []string       // virtual environments left out
	sources  []ignoreSource // .gitignore files inside holding the marker
	unread   []unreadSource // .gitignore files inside that could not be read
	cargo    []string       // Cargo target/ folders left out
}

// read returns the node for rel, leaving out what excluder matches,
// virtual environments and Cargo build output. Symlinks are not followed.
func (s *treeScan) read(rel string, info os.FileInfo) *copyNode {
	node := &copyNode{rel: rel, info: info}
	if !info.IsDir() {
		return node
	}
	entries, err := afero.ReadDir(s.fs, filepath.Join(s.root, rel))
	if err != nil {
		node.readErr = err
		return node
	}
	for _, e := range entries {
		child := path.Join(rel, e.Name())
		full := filepath.Join(s.root, child)
		// git reads it whether or not it is copied, and on a disk that
		// ignores case however it is spelled.
		if strings.EqualFold(e.Name(), ".gitignore") {
			source, marked, err := readGitignore(s.fs, full, rel, path.Join(rel, ".gitignore"))
			if err != nil {
				s.unread = append(s.unread, unreadSource{dir: rel, err: err})
			} else if marked {
				s.sources = append(s.sources, source)
			}
		}
		info, err := lstat(s.fs, full)
		if err != nil || s.leftOut(child, full, info) {
			continue
		}
		node.children = append(node.children, s.read(child, info))
	}
	return node
}

// leftOut says whether child is left out of the copy whatever it holds, so
// that a folder among these is never read. A virtual environment and a Cargo
// target/ are noted, to be reported.
func (s *treeScan) leftOut(child, full string, info os.FileInfo) bool {
	if s.excluder.Excluded(child) {
		return true
	}
	if info.IsDir() && isVenv(s.fs, full) {
		s.venvs = append(s.venvs, child)
		return true
	}
	if info.IsDir() && isCargoBuild(s.fs, full) {
		s.cargo = append(s.cargo, child)
		return true
	}
	return false
}

// paths appends the node's path and every path below it.
func (n *copyNode) paths(to []git.RulePath) []git.RulePath {
	to = append(to, git.RulePath{Path: n.rel, IsDir: n.info.IsDir()})
	for _, c := range n.children {
		to = c.paths(to)
	}
	return to
}

// prune drops the nodes that have a verdict against them. It returns what is
// left of n (nil: nothing) and what to report: one line for each folder left
// out whole, and one for each folder with files left out of it. A folder left
// with nothing to copy because of them is not created; an empty folder in it,
// or one that could not be listed, is something to copy.
func (n *copyNode) prune(verdicts map[string]verdict) (*copyNode, []IgnoredSkip) {
	if v := verdicts[n.rel]; v.reason != "" {
		return nil, []IgnoredSkip{v.skip(n.rel)}
	}
	if !n.info.IsDir() {
		return n, nil
	}

	kept := &copyNode{rel: n.rel, info: n.info, readErr: n.readErr}
	var folders []IgnoredSkip
	files := map[SkipReason]*IgnoredSkip{}
	for _, c := range n.children {
		k, skips := c.prune(verdicts)
		if k != nil {
			kept.children = append(kept.children, k)
		}
		if k == nil && !c.info.IsDir() {
			reason := skips[0].Reason
			if files[reason] == nil {
				files[reason] = &IgnoredSkip{Path: n.rel, Reason: reason}
			}
			files[reason].Files++
			files[reason].Rules = addRules(files[reason].Rules, skips[0].Rules)
			continue
		}
		folders = append(folders, skips...)
	}
	for _, reason := range []SkipReason{SkipMarked, SkipUnverified} {
		if s := files[reason]; s != nil {
			folders = append(folders, *s)
		}
	}
	if len(kept.children) == 0 && len(folders) > 0 {
		return nil, []IgnoredSkip{wholeFolder(n.rel, folders)}
	}
	return kept, folders
}

// wholeFolder is the one line for a folder left out because of everything in
// it, which parts lists.
func wholeFolder(rel string, parts []IgnoredSkip) IgnoredSkip {
	whole := IgnoredSkip{Path: rel, Reason: SkipMarked}
	for _, s := range parts {
		if s.Reason == SkipUnverified {
			whole.Reason = SkipUnverified
		}
		whole.Rules = addRules(whole.Rules, s.Rules)
	}
	slices.Sort(whole.Rules)
	return whole
}

// addRules appends the rules of more that are not in rules yet.
func addRules(rules, more []string) []string {
	for _, r := range more {
		if !slices.Contains(rules, r) {
			rules = append(rules, r)
		}
	}
	return rules
}

// copy writes n from the worktree at src to the one at dst, preserving
// permission bits on folders and files, and reproducing symlinks as
// symlinks. Below n it never overwrites an existing destination entry.
func (n *copyNode) copy(fs afero.Fs, src, dst string) error {
	from, to := filepath.Join(src, n.rel), filepath.Join(dst, n.rel)
	switch {
	case n.info.Mode()&os.ModeSymlink != 0:
		return copySymlink(fs, from, to)
	case !n.info.IsDir():
		return copyIgnoredFile(fs, from, to, n.info.Mode().Perm())
	}

	perm := n.info.Mode().Perm()
	if err := fs.MkdirAll(to, perm); err != nil {
		return err
	}
	// MkdirAll does not chmod an existing directory; force parity so the
	// copied tree keeps the source's access bits.
	if err := fs.Chmod(to, perm); err != nil {
		return err
	}
	if n.readErr != nil {
		return n.readErr
	}
	for _, c := range n.children {
		if exists, err := lexists(fs, filepath.Join(dst, c.rel)); err == nil && exists {
			continue
		}
		if err := c.copy(fs, src, dst); err != nil {
			return err
		}
	}
	return nil
}
