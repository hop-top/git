package git

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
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
// git makes the branch before it writes the upstream, and the next run would
// take a branch left without one as it is. So a branch whose upstream git
// will write is not made while config.lock is there. Another program can
// still take the lock between that look and git's write: the branch is then
// deleted at once, before any wait, and made again by a later try. A run
// killed while it waits has made no branch; one killed while git branch
// runs, or before that deletion, can leave it without its upstream.
func (g *Git) createBranch(dir, branch, start string, track bool) (bool, error) {
	args := []string{"branch"}
	if track {
		args = append(args, "--track")
	}
	args = append(args, branch, start)
	var refused error // git's own error, when it made no branch
	blocked := func() bool {
		// One that is there is for git branch to refuse.
		return !g.LocalBranchExists(dir, branch) && g.writesUpstream(dir, branch, start, track)
	}
	err := writeConfig(commonDir(g.Runner, dir), blocked, func() error {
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
		// git's hints tell how to set the upstream of the branch just deleted.
		return withoutHints(err)
	})
	if err == nil {
		return true, nil
	}
	if refused != nil && err == refused {
		return false, nil
	}
	return false, err
}

// withoutHints is git's error without the advice that came with it.
func withoutHints(err error) error {
	var kept strings.Builder
	for line := range strings.Lines(err.Error()) {
		if !strings.HasPrefix(line, "hint:") {
			kept.WriteString(line)
		}
	}
	return errors.New(kept.String())
}

// writesUpstream reports whether `git branch`, making branch at start,
// writes an upstream for it to the config, by the rules git has for that
// (setup_tracking). It is false when that cannot be told.
func (g *Git) writesUpstream(dir, branch, start string, track bool) bool {
	full, err := g.Runner.RunInDir(dir, "git", "rev-parse", "--verify", "--quiet", "--symbolic-full-name", start)
	full = strings.TrimSpace(full)
	if err != nil || full == "" {
		return false
	}
	mode := "true" // as --track, and as git has it when nothing is set
	if !track {
		if out, err := g.Runner.RunInDir(dir, "git", "config", "--get", "branch.autoSetupMerge"); err == nil {
			mode = strings.TrimSpace(out)
		}
	}
	name, local := strings.CutPrefix(full, "refs/heads/")
	switch strings.ToLower(mode) {
	case "", "false", "no", "off", "0":
		return false
	case "inherit":
		has := func(key string) bool {
			_, err := g.Runner.RunInDir(dir, "git", "config", "--get", "branch."+name+"."+key)
			return err == nil
		}
		return local && has("remote") && has("merge")
	}
	var sources []string // what the remotes fetch into start
	for _, specs := range g.fetchRefspecs(dir) {
		if src, ok := specs.source(full); ok {
			sources = append(sources, src)
		}
	}
	switch len(sources) {
	case 0:
		return local && (track || mode == "always")
	case 1:
		return mode != "simple" || sources[0] == "refs/heads/"+branch
	}
	return false // git calls that ambiguous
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
	tracking := g.trackingBranches(dir, branch)
	if len(tracking) == 0 {
		return nil
	}
	if _, err := g.Runner.RunInDir(dir, "git", "rev-parse", "--verify", "--quiet", branch+"^{commit}"); err == nil {
		return nil
	}
	var ref string
	if len(tracking) == 1 {
		for _, only := range tracking {
			ref = only
		}
	} else {
		remote, _ := g.Runner.RunInDir(dir, "git", "config", "--get", "checkout.defaultRemote")
		ref = tracking[strings.TrimSpace(remote)]
	}
	if ref == "" {
		return nil
	}
	_, err := g.createBranch(dir, branch, ref, false)
	return err
}

// trackingBranches are, by remote, the refs that are there for the remotes'
// branch of that name: where each remote's fetch refspecs put it.
func (g *Git) trackingBranches(dir, branch string) map[string]string {
	tracking := map[string]string{}
	for remote, specs := range g.fetchRefspecs(dir) {
		if ref, ok := specs.destination("refs/heads/" + branch); ok {
			tracking[remote] = ref
		}
	}
	if len(tracking) == 0 {
		return nil
	}
	args := []string{"for-each-ref", "--format=%(refname)"}
	args = append(args, slices.Sorted(maps.Values(tracking))...)
	out, err := g.Runner.RunInDir(dir, "git", args...)
	if err != nil {
		return nil
	}
	// A pattern also matches the refs under it, which are other names.
	there := strings.Fields(out)
	maps.DeleteFunc(tracking, func(_, ref string) bool { return !slices.Contains(there, ref) })
	return tracking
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
