package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/afero"

	"hop.top/git/internal/git"
)

// branchSafety captures the three signals that decide whether `git hop
// remove` may proceed without --force / --no-verify:
//   - Merged: branch tip is reachable from the compare target (its
//     recorded base; see resolveMergeTarget), OR its work
//     landed on the target under rewritten commits (squash- and
//     rebase-merges, never reachable from default; see
//     branchWorkLandedIn)
//   - Pushed: branch tip is reachable from origin/<branch>
//   - Clean:  no uncommitted changes or untracked files in the worktree
//
// A field is true only when we proved the positive. On any git error
// or missing ref, we set the field false so the gate fails closed.
//
// Finishes is not probed from the worktree: it says the removal runs
// git flow finish for the branch (hop.gitflow.enabled and a git-flow
// branch type), which merges it into the type's parent first.
type branchSafety struct {
	Merged   bool
	Pushed   bool
	Clean    bool
	Finishes bool
	// Target is the branch Merged was judged against and why: the
	// worktree's own base, not a hub-wide default. Zero when the safety
	// was built without a probe.
	Target compareTarget
	// TargetBehind names the remote-tracking ref (origin/next) the local
	// default branch Target names is behind, when the branch is not merged
	// and the default branch lags origin's: it may have been merged there
	// since the local branch was last updated. Empty otherwise.
	TargetBehind string
}

// inspectRemoveSafety is inspectBranchSafety against target, plus whether
// the removal of branch from the hub at hubPath runs git flow finish.
func inspectRemoveSafety(fs afero.Fs, g git.GitInterface, hubPath, dir, branch string, target compareTarget) branchSafety {
	s := inspectBranchSafety(g, dir, branch, target.Branch)
	s.Target = target
	s.Finishes = gitflowFinishes(fs, g, hubPath, branch)
	if !s.Merged && target.Source == compareSourceDefault {
		s.TargetBehind = behindOrigin(g, dir, target.Branch)
	}
	return s
}

// behindOrigin names the remote-tracking ref (origin/next) that the local
// branch is behind, "" when it is level with it or ahead, has none, or is
// not a local branch. It reads refs as they are and never fetches.
func behindOrigin(g git.GitInterface, dir, branch string) string {
	origin := originOfLocal(g, dir, branch)
	if origin == "" {
		return ""
	}
	out, err := g.RunInDir(dir, "git", "rev-list", "--count", branch+"..refs/remotes/"+origin)
	if err != nil {
		return ""
	}
	if n := strings.TrimSpace(out); n == "" || n == "0" {
		return ""
	}
	return origin
}

// risky reports whether the removal needs the confirmation prompt: the
// gate asked for a flag (or would have, had it been passed).
func (s branchSafety) risky() bool {
	if s.Finishes {
		return !s.Clean
	}
	return !s.Merged || !s.Clean
}

// inspectBranchSafety probes the worktree at dir to populate
// branchSafety. dir must be a real worktree on disk; defaultBranch is
// the branch Merged is judged against (the worktree's resolved compare
// target; see resolveMergeTarget) and may be empty (in which case Merged is reported
// false, since we can't compare).
func inspectBranchSafety(g git.GitInterface, dir, branch, defaultBranch string) branchSafety {
	s := branchSafety{}

	if defaultBranch != "" && branch != defaultBranch {
		s.Merged = branchMergedInto(g, dir, branch, defaultBranch)
	}

	// Pushed: origin/<branch> exists AND branch has no commits ahead of it.
	if _, err := g.RunInDir(dir, "git", "rev-parse", "--verify", "refs/remotes/origin/"+branch); err == nil {
		out, err := g.RunInDir(dir, "git", "rev-list", "--count", branch, "--not", "refs/remotes/origin/"+branch)
		if err == nil && strings.TrimSpace(out) == "0" {
			s.Pushed = true
		}
	}

	// Clean: status --porcelain output is empty.
	if status, err := g.GetStatus(dir); err == nil {
		s.Clean = status.Clean
	}

	return s
}

// branchMergedInto reports whether branch's work is on target: its tip is
// reachable from it (no commits ahead, rev-list --count <branch> --not
// <target>), or it landed under rewritten commits (branchWorkLandedIn).
// The rewritten-merge probes run second: they are the more expensive, and
// only the topology answer is cheap.
//
// Topology is necessary for a merge-commit merge but not for a squash- or
// rebase-merge: those land rewritten commits on the target, so the branch
// tip is never reachable and the count stays > 0 even though the work
// has shipped.
func branchMergedInto(g git.GitInterface, dir, branch, target string) bool {
	out, err := g.RunInDir(dir, "git", "rev-list", "--count", branch, "--not", target)
	if err == nil && strings.TrimSpace(out) == "0" {
		return true
	}
	return branchWorkLandedIn(g, dir, branch, target)
}

// branchWorkLandedIn reports whether branch's work is on defaultBranch
// under rewritten commits: squash-merged (branchContentMergedInto) or
// rebase-merged (branchPatchesInDefault). Each probe misses what the
// other sees, so the branch counts as merged when either says so. It is
// the one test of a rewritten merge that remove's gate, remove --merged,
// status's "merged" label and doctor's missing-worktree cleanup
// (mergedIntoDefault) share.
func branchWorkLandedIn(g git.GitInterface, dir, branch, defaultBranch string) bool {
	return branchContentMergedInto(g, dir, branch, defaultBranch) ||
		branchPatchesInDefault(g, dir, branch, defaultBranch)
}

// branchPatchesInDefault reports whether every commit branch has that
// defaultBranch lacks has a patch-equivalent commit on defaultBranch:
// `git cherry <default> <branch>` lists at least one commit and marks
// none of them '+'. That is what a rebase-merge leaves, each commit
// replayed under a new SHA, and it holds after later commits on default
// changed the same lines again, where the in-memory merge of
// branchContentMergedInto no longer reproduces default's tree.
//
// Fails closed like branchContentMergedInto: an error or an empty list
// (nothing to compare; topology answers that case) returns false.
func branchPatchesInDefault(g git.GitInterface, dir, branch, defaultBranch string) bool {
	out, err := g.RunInDir(dir, "git", "cherry", defaultBranch, branch)
	if err != nil {
		return false
	}
	listed := false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			return false
		}
		listed = true
	}
	return listed
}

// branchContentMergedInto reports whether branch contributes any content
// that defaultBranch does not already have. True means the branch is
// content-equivalent to default — the fingerprint a squash- or
// rebase-merge leaves behind, where the shipped commits were rewritten
// and the original tip is unreachable from default.
//
// The probe merges branch into defaultBranch in memory and compares the
// resulting tree with defaultBranch's current tree. Identical trees mean
// merging would be a no-op, i.e. the branch's content already landed.
//
// Two simpler-looking probes were measured and rejected:
//
//   - `git diff <default>...<branch>` (three-dot) is defined as
//     merge-base(default, branch)..branch, so it reports what the branch
//     added since diverging and is blind to default having absorbed it.
//     For a squash-merged branch it is always non-empty — the check would
//     never fire.
//   - `git diff <default> <branch>` (two-dot) compares the two tips
//     wholesale, so any unrelated commit landing on default afterwards
//     makes it non-empty. It answers "are these trees identical", not
//     "does the branch add anything new".
//
// `git cherry` alone is likewise unsuitable: it matches per-commit
// patch-ids, and a squash-merge collapses N commits into one whose
// patch-id equals none of them. It covers what this probe misses, though
// (see branchPatchesInDefault), and branchWorkLandedIn runs both.
//
// Fails closed. A false positive here lets `git hop remove --merged`
// delete work that never shipped, so every uncertain path — a missing
// ref, an unreadable tree, a git predating merge-tree --write-tree
// (added in 2.38; this project documents a 2.7 floor) — returns false.
// The cost of a false negative is only that the user passes --force.
func branchContentMergedInto(g git.GitInterface, dir, branch, defaultBranch string) bool {
	// Tree that results from merging branch into defaultBranch. Emits the
	// tree OID on stdout and exits non-zero when a ref cannot be resolved
	// or the subcommand is unsupported.
	merged, err := g.RunInDir(dir, "git", "merge-tree", "--write-tree", defaultBranch, branch)
	if err != nil {
		return false
	}
	mergedTree := strings.TrimSpace(merged)
	if mergedTree == "" {
		return false
	}

	current, err := g.RunInDir(dir, "git", "rev-parse", defaultBranch+"^{tree}")
	if err != nil {
		return false
	}
	currentTree := strings.TrimSpace(current)
	if currentTree == "" {
		return false
	}

	return mergedTree == currentTree
}

// removeGate decides whether the remove can proceed and returns a
// human-readable error explaining what the user must do.
//
// Matrix (per spec):
//
//	merged | pushed | dirty | requires
//	-------|--------|-------|----------------------
//	  no   |   no   |  any  | --force --no-verify
//	  no   |  yes   | dirty | --force --no-verify
//	  no   |  yes   | clean | --force
//	 yes   |  any   | dirty | --no-verify
//	 yes   |  any   | clean | (silent pass)
//
// The two flags answer independent checks. --force covers the
// not-merged check. --no-verify covers uncommitted or untracked files
// (regardless of merge state) and unpushed commits (only relevant when
// unmerged: a merged branch's commits already live on default). Being
// pushed protects the branch's commits, never its worktree files, so a
// dirty worktree always needs --no-verify.
//
// A branch git flow finish handles (s.Finishes) skips the not-merged
// check and the unpushed-commits check: finish merges the branch into
// its type's parent before the worktree goes, so its commits stay on the
// parent, local like any git flow finish leaves them. Its worktree must
// be clean whatever the flags: finish runs there, checking the parent
// out over any changes, and the removal would then discard them, so
// --no-verify does not cover it.
//
// The hint names the complete flag set for the branch's state, not just
// the flags still missing, plus --no-prompt. Satisfying the gate is
// necessary but not sufficient for a scripted removal: any branch that
// trips the gate also trips the confirmation prompt that runs straight
// after, so a hint listing only the gate flags is a dead end on a
// non-interactive stdin. The hint is the full retry that succeeds in
// one shot.
func removeGate(s branchSafety, force, noVerify bool) error {
	dirty := !s.Clean
	if s.Finishes {
		if !dirty {
			return nil
		}
		return fmt.Errorf(
			"worktree has uncommitted changes or untracked files, and git flow finish runs in it before it is removed; " +
				"commit or stash them first; to discard them and remove the branch unfinished: " +
				"git -c hop.gitflow.enabled=false hop remove <branch> --force --no-verify")
	}
	needForce := !s.Merged
	needNoVerify := dirty || (!s.Merged && !s.Pushed)

	if (!needForce || force) && (!needNoVerify || noVerify) {
		return nil
	}

	into := "default"
	if s.Target.Branch != "" {
		into = s.Target.String()
	}
	var reasons []string
	switch {
	case !s.Merged && !s.Pushed:
		reasons = append(reasons, "branch is not merged into "+into+" and not pushed to origin")
	case !s.Merged:
		reasons = append(reasons, "branch is not merged into "+into)
	}
	if !s.Merged && s.Target.Note != "" {
		reasons = append(reasons, s.Target.Note)
	}
	// Before --force: the branch may have been merged on origin since the
	// local default branch was last updated.
	fetch := ""
	if !s.Merged && s.TargetBehind != "" {
		reasons = append(reasons, fmt.Sprintf("'%s' is behind '%s'", s.Target.Branch, s.TargetBehind))
		fetch = fmt.Sprintf("if it was merged on origin, run 'git fetch' and update '%s' first; ", s.Target.Branch)
	}
	if dirty {
		reasons = append(reasons, "worktree has uncommitted changes or untracked files")
	}

	var flags []string
	if needForce {
		flags = append(flags, "--force")
	}
	if needNoVerify {
		flags = append(flags, "--no-verify")
	}

	return fmt.Errorf(
		"%s; %spass %s to remove it anyway "+
			"(add --no-prompt when running non-interactively)",
		strings.Join(reasons, ", and "), fetch, strings.Join(flags, " "),
	)
}
