package git

import (
	"regexp"
	"slices"
	"strings"
)

// The commands here are the ones that write a branch's settings, which live
// in the shared config: see WriteConfig.

// createBranch creates branch at start with `git branch`, which sets its
// upstream as `git worktree add -b` would (that command runs git branch
// itself), but without a checkout and its hook. It returns false, nil when
// git refused for a reason other than the config, for the caller's
// `git worktree add` to report. A branch whose upstream could not be written
// is deleted again, so that the next run does not take it as it is.
func (g *Git) createBranch(dir, branch, start string, track bool) (bool, error) {
	args := []string{"branch"}
	if track {
		args = append(args, "--track")
	}
	ours := false // a refused write left the branch behind
	var refused error
	err := WriteConfig(g.Runner, dir, func() error {
		run := slices.Clone(args)
		if ours {
			run = append(run, "-f")
		}
		_, refused = g.Runner.RunInDir(dir, "git", append(run, branch, start)...)
		ours = ours || isConfigLocked(refused)
		return refused
	})
	switch {
	case err == nil:
		return true, nil
	case ours:
		// update-ref writes no config, so config.lock does not stop it.
		_, _ = g.Runner.RunInDir(dir, "git", "update-ref", "-d", "refs/heads/"+branch)
		return false, err
	case err == refused:
		return false, nil
	}
	return false, err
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
	out, err := g.Runner.RunInDir(dir, "git", "for-each-ref", "--format=%(refname)", "refs/remotes/*/"+branch)
	refs := strings.Fields(out)
	if err != nil || len(refs) == 0 {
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
	_, err = g.createBranch(dir, branch, ref, false)
	return err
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
