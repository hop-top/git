package services

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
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
	venvs    []string // virtual environments left out
	marker   bool     // a .gitignore inside may hold IgnoredCopyMarker
}

// read returns the node for rel, leaving out what excluder matches and
// virtual environments. Symlinks are not followed.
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
		if strings.EqualFold(e.Name(), ".gitignore") && mayHoldMarker(s.fs, full) {
			s.marker = true
		}
		if s.excluder.Excluded(child) {
			continue
		}
		info, err := lstat(s.fs, full)
		if err != nil {
			continue
		}
		if info.IsDir() && isVenv(s.fs, full) {
			s.venvs = append(s.venvs, child)
			continue
		}
		node.children = append(node.children, s.read(child, info))
	}
	return node
}

// paths appends the node's path and every path below it.
func (n *copyNode) paths(to []string) []string {
	to = append(to, n.rel)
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
func (n *copyNode) prune(verdicts map[string]SkipReason) (*copyNode, []IgnoredSkip) {
	if reason := verdicts[n.rel]; reason != "" {
		return nil, []IgnoredSkip{{Path: n.rel, Reason: reason}}
	}
	if !n.info.IsDir() {
		return n, nil
	}

	kept := &copyNode{rel: n.rel, info: n.info, readErr: n.readErr}
	var folders []IgnoredSkip
	files := map[SkipReason]int{}
	for _, c := range n.children {
		k, skips := c.prune(verdicts)
		if k != nil {
			kept.children = append(kept.children, k)
		}
		if k == nil && !c.info.IsDir() {
			files[skips[0].Reason]++
			continue
		}
		folders = append(folders, skips...)
	}

	if len(kept.children) == 0 && len(folders)+len(files) > 0 {
		reason := SkipMarked
		for _, s := range folders {
			if s.Reason == SkipUnverified {
				reason = SkipUnverified
			}
		}
		if files[SkipUnverified] > 0 {
			reason = SkipUnverified
		}
		return nil, []IgnoredSkip{{Path: n.rel, Reason: reason}}
	}
	for _, reason := range []SkipReason{SkipMarked, SkipUnverified} {
		if files[reason] > 0 {
			folders = append(folders, IgnoredSkip{Path: n.rel, Reason: reason, Files: files[reason]})
		}
	}
	return kept, folders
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
