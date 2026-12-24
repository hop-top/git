package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/docker"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// An add that is cut off (Ctrl-C, a kill, a power loss) leaves its worktree
// as it is: a hook or the user may have put files in it. The next add of the
// same branch finds it unfinished (hop.UnfinishedAdd) and runs the steps
// after the checkout again, each of which leaves what is already done alone.

// unfinishedWorktree reports whether git has a worktree at path that an add
// of branch can go on with: one hop.json does not record, on branch, or on
// a detached HEAD when git flow start is yet to create branch in it.
func unfinishedWorktree(fs afero.Fs, g git.GitInterface, cfg *config.HubConfig, hubPath, path, branch string) bool {
	if isDir, err := afero.DirExists(fs, path); err != nil || !isDir {
		return false
	}
	for _, b := range cfg.Branches {
		if b.Path != "" && state.SamePath(config.ResolveWorktreePath(b.Path, hubPath), path) {
			return false
		}
	}
	list, err := g.WorktreeListPorcelain(hubPath)
	if err != nil {
		return false
	}
	for _, wt := range parseWorktreeList(list) {
		if state.SamePath(wt.path, path) {
			_, detached := wt.attrs["detached"]
			return wt.branch() == branch || detached && gitflowWouldStart(fs, g, hubPath, branch)
		}
	}
	return false
}

// gitflowWouldStart reports whether an add of branch creates it with git
// flow start.
func gitflowWouldStart(fs afero.Fs, g git.GitInterface, hubPath, branch string) bool {
	gitflow := newGitflowDetector(g, hubPath)
	info, err := branchDetectors(fs, g, gitflow).DetectBranch(branch, hubPath)
	return err == nil && gitflowStartsNewBranch(g, gitflow, info, hubPath, branch)
}

// resumeWorktree makes the unfinished worktree at p.WorktreePath what a
// checkout would have: complete, and at the start-point --from names.
func resumeWorktree(g git.GitInterface, p *addCreateParams, detached bool) error {
	if state.SamePath(p.Start.Source, p.WorktreePath) && p.Start.Source != "" {
		// Run in the unfinished worktree, which is not what it started from.
		p.Start = localDefaultStartPoint(g, p.HubPath, p.DefaultBranch, p.Start.Value, p.Start.Origin)
		p.StartPoint = p.Start.Spec
	}
	if !detached {
		if err := checkResumeStart(p.WM, p.Hopspace, p.HubPath, p.Branch, p.StartPoint, p.DefaultBranch); err != nil {
			return err
		}
	}
	return finishCheckout(p.FS, g, p.HubPath, p.WorktreePath)
}

// checkResumeStart refuses a --from that the unfinished worktree's branch is
// not at.
func checkResumeStart(wm *hop.WorktreeManager, hopspace *hop.Hopspace, hubPath, branch, startPoint, defaultBranch string) error {
	if !wm.EnforceStartPoint {
		return nil
	}
	e, target, err := wm.PreviewExistingBranch(hopspace, hubPath, branch, startPoint, defaultBranch)
	if err != nil {
		return err
	}
	if e.FastForwards() {
		return fmt.Errorf("branch '%s' is behind '%s' and checked out in the unfinished worktree\n"+
			"hint: omit --from to finish it as it is", branch, target)
	}
	return nil
}

// namedFiles is how many files the cut-off checkout warning names.
const namedFiles = 5

// finishCheckout completes a checkout that was killed: git writes the index
// last, so there is none then, and the worktree is still locked. Only
// missing files are written. The add's lock says that no git is at work.
func finishCheckout(fs afero.Fs, g git.GitInterface, hubPath, path string) error {
	gitDir, err := g.RunInDir(path, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	if done, err := afero.Exists(fs, filepath.Join(gitDir, "index")); done || err != nil {
		return err
	}
	if err := fs.Remove(filepath.Join(gitDir, "index.lock")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := g.RunInDir(path, "git", "reset", "--quiet"); err != nil {
		return err
	}
	// It fails for the files that are there, which it leaves alone.
	_, checkoutErr := g.RunInDir(path, "git", "checkout-index", "--all", "--quiet")
	missing, err := g.RunInDir(path, "git", "ls-files", "--deleted")
	if err != nil {
		return err
	}
	if missing != "" {
		return fmt.Errorf("could not finish the checkout of '%s': %w", path, checkoutErr)
	}
	if list, err := g.WorktreeListPorcelain(hubPath); err == nil {
		if _, locked := worktreeLock(list, path); locked {
			if _, err := g.RunInDir(hubPath, "git", "worktree", "unlock", path); err != nil {
				return err
			}
		}
	}
	if changed, err := g.RunInDir(path, "git", "diff", "--name-only"); err == nil && changed != "" {
		names := strings.Split(changed, "\n")
		more := ""
		if n := len(names) - namedFiles; n > 0 {
			names, more = names[:namedFiles], fmt.Sprintf(" and %d more", n)
		}
		output.Warn("the checkout was cut off, and files differ from the branch, maybe incomplete: %s%s", strings.Join(names, ", "), more)
		output.Hint("'git -C %s checkout -- <file>' restores one", path)
	}
	return nil
}

// keepEnvFile moves the .env of an unfinished worktree to the trash when the
// environment set-up, about to write it, would lose lines the user added.
// source is the worktree it may have been copied from.
func keepEnvFile(fs afero.Fs, d *docker.Docker, path, source string) {
	file := filepath.Join(path, ".env")
	data, err := afero.ReadFile(fs, file)
	if err != nil {
		return
	}
	if copied, err := afero.ReadFile(fs, filepath.Join(source, ".env")); err == nil && bytes.Equal(copied, data) {
		return
	}
	own := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		own = own || line != "" && line != "# Generated by git-hop" &&
			!strings.HasPrefix(line, "HOP_PORT_") && !strings.HasPrefix(line, "HOP_VOLUME_")
	}
	if !own || !d.HasDockerEnv(path) {
		return
	}
	kept, err := services.NewTrash(fs).Move(file)
	if err != nil {
		output.Warn("could not keep %s: %v", file, err)
		return
	}
	output.Warn(".env is written again; the one that was there is at %s", kept)
}
