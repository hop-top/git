package git

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The commands here are the ones that write a branch's settings, which live
// in the shared config: see WriteConfig.

// createBranch creates branch at start with `git branch`, which sets its
// upstream as `git worktree add -b` would (that command runs git branch
// itself), but without a checkout and its hook. It returns false, nil when
// git refused before making the branch, for the caller's `git worktree add`
// to report.
//
// git makes the branch before it writes the upstream. When that write fails
// the branch is deleted at once, before any wait, and made again by the next
// try: a run that is killed leaves none behind, and the next run does not
// take a branch without its upstream as it is.
func (g *Git) createBranch(dir, branch, start string, track bool) (bool, error) {
	args := []string{"branch"}
	if track {
		args = append(args, "--track")
	}
	args = append(args, branch, start)
	var refused error // git's own error, when it made no branch
	err := WriteConfig(g.Runner, dir, func() error {
		refused = nil
		existed := g.LocalBranchExists(dir, branch)
		oid := g.startCommit(dir, start)
		_, err := g.Runner.RunInDir(dir, "git", args...)
		if err == nil {
			return nil
		}
		if existed || takenByAnother(err) {
			refused = err
			return err
		}
		made, probe := g.BranchExists(dir, branch)
		if probe != nil {
			return fmt.Errorf("%w: cannot tell whether '%s' was created: %w\n%v", ErrBranchKept, branch, probe, err)
		}
		if !made {
			refused = err
			return err
		}
		if undo := g.undoBranch(dir, branch, oid); undo != nil {
			return fmt.Errorf("%w: '%s' was created and its upstream was not written; %v\n%v",
				ErrBranchKept, branch, undo, err)
		}
		return err
	})
	if err == nil {
		return true, nil
	}
	if refused != nil && err == refused {
		return false, nil
	}
	return false, err
}

// takenByAnother reports whether git branch failed because the name or its
// ref was in use, so that a branch now there is not this run's.
func takenByAnother(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "cannot lock ref")
}

// startCommit is the commit git branch puts a branch at for start, "" when
// it cannot be told.
func (g *Git) startCommit(dir, start string) string {
	out, err := g.Runner.RunInDir(dir, "git", "rev-parse", "--verify", "--quiet", start+"^{commit}")
	if err != nil {
		// git branch takes A...B for the merge base of the two.
		a, b, ok := strings.Cut(start, "...")
		if !ok {
			return ""
		}
		out, err = g.Runner.RunInDir(dir, "git", "merge-base", cmp.Or(a, "HEAD"), cmp.Or(b, "HEAD"))
		if err != nil {
			return ""
		}
	}
	return strings.TrimSpace(out)
}

// undoBranch deletes the branch this run made at oid, unless someone has
// taken it up since: checked out, or moved. The error says which.
func (g *Git) undoBranch(dir, branch, oid string) error {
	ref := "refs/heads/" + branch
	list, err := g.WorktreeListPorcelain(dir)
	if err != nil {
		return fmt.Errorf("it is left, as the worktrees cannot be listed: %w", err)
	}
	var path string
	for line := range strings.Lines(list) {
		line = strings.TrimRight(line, "\r\n")
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			path = p
		}
		if line == "branch "+ref {
			return fmt.Errorf("it is left, as it is checked out at '%s' now", path)
		}
	}
	if oid == "" {
		return fmt.Errorf("it is left, as the commit it was created at is not known")
	}
	// update-ref writes no config, so config.lock does not stop it, and it
	// deletes only a ref that is still at oid.
	if _, err := g.Runner.RunInDir(dir, "git", "update-ref", "-d", ref, oid); err != nil {
		return fmt.Errorf("it is left, as it could not be deleted at %s: %w", oid, err)
	}
	return nil
}

// addNewBranch is `git worktree add -b branch path start`, with the branch
// created on its own first. start "" is HEAD.
func (g *Git) addNewBranch(dir, branch, path, start string, track bool) error {
	from := start
	if from == "" {
		from = "HEAD"
	}
	made, err := g.createBranch(dir, branch, from, track)
	if err != nil {
		return err
	}
	if made {
		return WorktreeAdd(g.Runner, g.worktreeLock, dir, path, branch)
	}
	args := []string{"-b", branch, path}
	if track {
		args = append(args, "--track")
	}
	if start != "" {
		args = append(args, start)
	}
	// Without a start git may infer --orphan, which git branch cannot.
	return WorktreeAdd(g.Runner, g.worktreeLock, dir, args...)
}

// createGuessedBranch creates branch from the remote branch `git worktree
// add <path> <branch>` would create it from, so that the worktree add which
// follows writes no config. It does nothing when branch names a commit
// already, or when no one remote branch of that name stands out.
func (g *Git) createGuessedBranch(dir, branch string) error {
	refs := g.remoteBranches(dir, branch)
	if len(refs) == 0 {
		return nil
	}
	if _, err := g.Runner.RunInDir(dir, "git", "rev-parse", "--verify", "--quiet", branch+"^{commit}"); err == nil {
		return nil
	}
	ref := refs[0]
	if len(refs) > 1 {
		remote, _ := g.Runner.RunInDir(dir, "git", "config", "--get", "checkout.defaultRemote")
		ref = "refs/remotes/" + strings.TrimSpace(remote) + "/" + branch
		if !slices.Contains(refs, ref) {
			return nil
		}
	}
	_, err := g.createBranch(dir, branch, ref, false)
	return err
}

// remoteBranches are the tracking refs of branch, one per remote that has
// it. A remote's name may hold slashes.
func (g *Git) remoteBranches(dir, branch string) []string {
	out, err := g.Runner.RunInDir(dir, "git", "remote")
	remotes := strings.Fields(out)
	if err != nil || len(remotes) == 0 {
		return nil
	}
	want := make([]string, len(remotes))
	for i, remote := range remotes {
		want[i] = "refs/remotes/" + remote + "/" + branch
	}
	out, err = g.Runner.RunInDir(dir, "git", append([]string{"for-each-ref", "--format=%(refname)"}, want...)...)
	if err != nil {
		return nil
	}
	// A pattern also matches the refs under it.
	return slices.DeleteFunc(strings.Fields(out), func(ref string) bool { return !slices.Contains(want, ref) })
}

// DeleteLocalBranch deletes a local branch
func (g *Git) DeleteLocalBranch(dir, branch string) error {
	common := commonDir(g.Runner, dir)
	// git deletes the branch and keeps its settings when the config is
	// locked, and succeeds. So wait for a writer, but delete even when the
	// lock stays.
	_ = awaitConfig(common)
	return underConfigLock(common, func() error {
		_, err := g.Runner.RunInDir(dir, "git", "branch", "-D", branch)
		return err
	})
}

// RenameBranch renames a local branch and its settings.
func (g *Git) RenameBranch(dir, oldBranch, newBranch string) error {
	common := commonDir(g.Runner, dir)
	// git renames the branch and then fails on a locked config, so do not
	// start while it is.
	if err := awaitConfig(common); err != nil {
		return err
	}
	err := underConfigLock(common, func() error {
		_, err := g.Runner.RunInDir(dir, "git", "branch", "-m", oldBranch, newBranch)
		return err
	})
	if !isConfigLocked(err) || !g.LocalBranchExists(dir, newBranch) {
		return err
	}
	// Renamed, with another writer in between: move the settings.
	return WriteConfig(g.Runner, dir, func() error {
		own := `^branch\.` + regexp.QuoteMeta(oldBranch) + `\.[^.]+$`
		if _, err := g.Runner.RunInDir(dir, "git", "config", "--get-regexp", own); err != nil {
			return nil // it has none
		}
		_, err := g.Runner.RunInDir(dir, "git", "config", "--rename-section",
			"branch."+oldBranch, "branch."+newBranch)
		return err
	})
}
