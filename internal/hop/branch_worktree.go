package hop

import (
	"strings"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/state"
)

// PorcelainWorktree is one record from `git worktree list --porcelain`.
// Branch is the short name (without refs/heads/ prefix) when present;
// Bare marks the bare-repo entry that heads the list; Detached marks a
// detached-HEAD worktree (HEAD present, no branch line).
type PorcelainWorktree struct {
	Path     string
	Branch   string
	Bare     bool
	Detached bool
}

// ParseWorktreeListPorcelain parses `git worktree list --porcelain`
// output. Records are separated by blank lines; each record's first line
// is "worktree <path>", followed by one of "bare", "detached", or
// "HEAD <sha>\nbranch refs/heads/<n>".
//
// Unknown lines inside a record are tolerated (forward-compatible with
// future git porcelain extensions). Empty input returns nil.
func ParseWorktreeListPorcelain(s string) []PorcelainWorktree {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []PorcelainWorktree
	var cur PorcelainWorktree
	flush := func() {
		if cur.Path != "" {
			out = append(out, cur)
		}
		cur = PorcelainWorktree{}
	}
	for _, line := range strings.Split(s, "\n") {
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.Path = strings.TrimPrefix(line, "worktree ")
		case line == "bare":
			cur.Bare = true
		case line == "detached":
			cur.Detached = true
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimPrefix(line, "branch ")
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		}
	}
	flush()
	return out
}

// BranchWorktree is where a branch's worktree is and how it was found.
type BranchWorktree struct {
	// Path is the worktree directory, as hop.json spells it when it has a
	// record of it, else as git does.
	Path string
	// Key is hop.json's record of that directory; "" when hop.json has
	// none (a worktree made with plain git).
	Key string
	// CheckedOut is true when git reports the branch checked out at Path;
	// false when the record's key or directory name was all there was.
	CheckedOut bool
}

// ResolveBranchWorktree finds the worktree of branch in the hub: the
// worktree git reports it checked out (git worktree list --porcelain),
// whatever name hop.json records it under; else the record keyed by
// branch. A registry git cannot list leaves the key as the only
// evidence.
func (h *Hub) ResolveBranchWorktree(g git.GitInterface, branch string) (BranchWorktree, bool) {
	if branch == "" {
		return BranchWorktree{}, false
	}
	var listed []PorcelainWorktree
	if g != nil {
		if out, err := g.WorktreeListPorcelain(h.Path); err == nil {
			listed = ParseWorktreeListPorcelain(out)
		}
	}
	rec, keyed := h.Config.Branches[branch]
	keyPath := ""
	if keyed {
		keyPath = config.ResolveWorktreePath(rec.Path, h.Path)
		// The record keyed by branch answers unless git has another branch
		// checked out at its path (the record is named after a branch that
		// has since moved on).
		if !holdsOtherBranch(listed, keyPath, branch) {
			return BranchWorktree{Path: keyPath, Key: branch}, true
		}
	}
	for _, wt := range listed {
		if wt.Bare || wt.Branch != branch || state.SamePath(wt.Path, h.Path) {
			continue
		}
		key := h.keyForPath(wt.Path)
		path := wt.Path
		if key != "" {
			// The path hop.json spells, which the hub's other paths follow.
			path = config.ResolveWorktreePath(h.Config.Branches[key].Path, h.Path)
		}
		return BranchWorktree{Path: path, Key: key, CheckedOut: true}, true
	}
	if !keyed {
		return BranchWorktree{}, false
	}
	return BranchWorktree{Path: keyPath, Key: branch}, true
}

// holdsOtherBranch reports whether git lists a worktree at path with a
// branch other than branch checked out.
func holdsOtherBranch(listed []PorcelainWorktree, path, branch string) bool {
	for _, wt := range listed {
		if !wt.Bare && wt.Branch != "" && wt.Branch != branch && state.SamePath(wt.Path, path) {
			return true
		}
	}
	return false
}

// keyForPath is the hop.json key of the record whose directory is path,
// or "".
func (h *Hub) keyForPath(path string) string {
	for key, rec := range h.Config.Branches {
		if rec.Path != "" && state.SamePath(config.ResolveWorktreePath(rec.Path, h.Path), path) {
			return key
		}
	}
	return ""
}

// CheckedOutBranches is the set of branches git reports checked out in
// the hub's worktrees.
func (h *Hub) CheckedOutBranches(g git.GitInterface) map[string]bool {
	set := map[string]bool{}
	if g == nil {
		return set
	}
	out, err := g.WorktreeListPorcelain(h.Path)
	if err != nil {
		return set
	}
	for _, wt := range ParseWorktreeListPorcelain(out) {
		if !wt.Bare && wt.Branch != "" {
			set[wt.Branch] = true
		}
	}
	return set
}
