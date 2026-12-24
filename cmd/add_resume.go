package cmd

import (
	"bytes"
	"context"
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
	"hop.top/git/internal/proc"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// An add that is cut off (Ctrl-C, a kill, a power loss) leaves its worktree
// as it is: a hook or the user may have put files in it. The next add of the
// same branch finds it marked unfinished (hop.AddStageOf) and runs the steps
// after the checkout again, each of which leaves what is already done alone.

// interruptedError is an add ended by a signal, for the caller to end the
// process with. Finished says that the worktree was done by then.
type interruptedError struct {
	Signal   os.Signal
	Finished bool
}

func (e *interruptedError) Error() string { return "interrupted: " + e.Signal.String() }

// interruptibleAdd is createHopWorktree for a caller with work left after it:
// a signal ends it between two steps, once the command it waits for has been
// told to end, and comes back as an *interruptedError.
func interruptibleAdd(p addCreateParams) (addCreateResult, error) {
	var res addCreateResult
	var err error
	sig := services.Interruptible(func(ctx context.Context) {
		defer context.AfterFunc(ctx, proc.Stop)()
		res, err = createHopWorktree(ctx, p)
	})
	if sig != nil {
		return res, &interruptedError{Signal: sig, Finished: err == nil}
	}
	return res, err
}

// canResume returns why an add of branch cannot go on with the unfinished
// worktree at path: it must be on branch, or on a detached HEAD when git flow
// start is yet to create branch in it.
func canResume(fs afero.Fs, g git.GitInterface, hubPath, path, branch string) error {
	list, err := g.WorktreeListPorcelain(hubPath)
	if err != nil {
		return err
	}
	for _, wt := range parseWorktreeList(list) {
		if !state.SamePath(wt.path, path) {
			continue
		}
		on := "on '" + wt.branch() + "'"
		if _, detached := wt.attrs["detached"]; detached {
			if gitflowWouldStart(fs, g, hubPath, branch) {
				return nil
			}
			on = "on no branch"
		}
		if wt.branch() == branch {
			return nil
		}
		return fmt.Errorf("an interrupted add left the worktree at '%s' unfinished, and it is %s now\n"+
			"hint: 'git -C %s switch %s', then add it again", path, on, path, branch)
	}
	return fmt.Errorf("the unfinished worktree at '%s' belongs to another repository", path)
}

// gitflowWouldStart reports whether an add of branch creates it with git
// flow start.
func gitflowWouldStart(fs afero.Fs, g git.GitInterface, hubPath, branch string) bool {
	gitflow := newGitflowDetector(g, hubPath)
	info, err := branchDetectors(fs, g, gitflow).DetectBranch(branch, hubPath)
	return err == nil && gitflowStartsNewBranch(g, gitflow, info, hubPath, branch)
}

// leftByAdd reports whether reason is that of git's lock of the worktree at
// path because an add was killed during its checkout.
func leftByAdd(reason, path string) bool {
	return reason == hop.AddLockReason && hop.AddRunning(path) == nil
}

// unlockUnfinished drops git's lock of the worktree at path when a killed
// checkout left it there, so that git takes the worktree for any other.
func unlockUnfinished(g git.GitInterface, gitDir, path string) {
	if reason, locked := gitWorktreeLock(g, gitDir, path); !locked || !leftByAdd(reason, path) {
		return
	}
	if _, err := g.RunInDir(gitDir, "git", "worktree", "unlock", path); err != nil {
		output.Warn("could not unlock the unfinished worktree at %s: %v", path, err)
	}
}

// resumeWorktree makes the unfinished worktree at p.WorktreePath what a
// checkout would have: complete, and at the start-point --from names.
func resumeWorktree(g git.GitInterface, p *addCreateParams, stage hop.AddStage, detached bool) error {
	if p.Start.Source != "" && state.SamePath(p.Start.Source, p.WorktreePath) {
		// Run in the unfinished worktree, which is not what it started from.
		p.Start = localDefaultStartPoint(g, p.HubPath, p.DefaultBranch, p.Start.Value, p.Start.Origin)
		p.StartPoint = p.Start.Spec
	}
	if !detached {
		if err := checkResumeStart(p.WM, p.Hopspace, p.HubPath, p.Branch, p.StartPoint, p.DefaultBranch); err != nil {
			return err
		}
	}
	if stage == hop.AddCheckout {
		return finishCheckout(p.FS, g, p.WorktreePath)
	}
	if missing, err := listFiles(g, p.WorktreePath, "ls-files", "--deleted"); err != nil {
		return err
	} else if len(missing) > 0 {
		output.Warn("tracked files are missing from the worktree, and stay so: %s", someFiles(missing))
		output.Hint("'git -C %s checkout -- <file>' restores one", p.WorktreePath)
	}
	return nil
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

// finishCheckout completes a checkout that was killed. git writes the index
// last, so there is none then, or only what the user has staged since. Only
// missing files are written.
func finishCheckout(fs afero.Fs, g git.GitInterface, path string) error {
	gitDir, err := g.RunInDir(path, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	indexed, err := afero.Exists(fs, filepath.Join(gitDir, "index"))
	if err != nil {
		return err
	}
	if indexed {
		// Add the branch's files to what is staged. It fails when a file
		// staged differs from the branch's: that one is unstaged below.
		var none string
		if none, err = g.RunInDir(path, "git", "mktree"); err == nil {
			_, err = g.RunInDir(path, "git", "read-tree", "-m", none, "HEAD")
		}
	} else if err := fs.Remove(filepath.Join(gitDir, "index.lock")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !indexed || err != nil {
		if _, err := g.RunInDir(path, "git", "reset", "--quiet"); err != nil {
			return err
		}
	}
	// It fails for the files that are there, which it leaves alone.
	_, checkoutErr := g.RunInDir(path, "git", "checkout-index", "--all", "--quiet")
	missing, err := listFiles(g, path, "ls-files", "--deleted")
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return fmt.Errorf("could not finish the checkout of '%s', which lacks %s: %w", path, someFiles(missing), checkoutErr)
	}
	if changed, err := listFiles(g, path, "diff", "--name-only"); err == nil && len(changed) > 0 {
		output.Warn("the checkout was cut off, and files differ from the branch, maybe incomplete: %s", someFiles(changed))
		output.Hint("'git -C %s checkout -- <file>' restores one", path)
	}
	return nil
}

// listFiles returns the files a git command lists, run in path with -z.
func listFiles(g git.GitInterface, path, command string, args ...string) ([]string, error) {
	out, err := g.RunInDir(path, "git", append([]string{command, "-z"}, args...)...)
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), err
}

// namedFiles is how many files someFiles names.
const namedFiles = 20

func someFiles(files []string) string {
	if more := len(files) - namedFiles; more > 0 {
		return fmt.Sprintf("%s and %d more ('git status' lists them)", strings.Join(files[:namedFiles], ", "), more)
	}
	return strings.Join(files, ", ")
}

// keepEnvFile moves the .env of the unfinished worktree of t to the trash when
// the environment set-up, about to write it, would lose lines git-hop did not
// write. source is the worktree it may have been copied from. An error says
// that it could not, and must not be written over.
func keepEnvFile(fs afero.Fs, d *docker.Docker, t services.EnvTarget, source string) error {
	file := filepath.Join(t.Root, ".env")
	data, err := afero.ReadFile(fs, file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if copied, err := afero.ReadFile(fs, filepath.Join(source, ".env")); err == nil && bytes.Equal(copied, data) {
		return nil
	}
	written := recordedEnvLines(fs, t)
	own := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		own = own || line != "" && !written[line]
	}
	if !own || !d.HasDockerEnv(t.Root) {
		return nil
	}
	kept, err := services.NewTrash(fs).Move(file)
	if err != nil {
		return err
	}
	output.Warn(".env is written again; the one that was there is at %s", kept)
	return nil
}

// recordedEnvLines are the lines of the .env git-hop writes for t, from the
// ports and volumes recorded for it.
func recordedEnvLines(fs afero.Fs, t services.EnvTarget) map[string]bool {
	lines := map[string]bool{"# Generated by git-hop": true}
	key := hop.HopspaceKey(t.HopspacePath, t.HubPath, t.Root, t.Branch)
	loader := config.NewLoader(fs)
	if ports, err := loader.LoadPortsConfig(t.HopspacePath); err == nil {
		for name, port := range ports.Branches[key].Ports {
			lines[fmt.Sprintf("HOP_PORT_%s=%d", strings.ToUpper(name), port)] = true
		}
	}
	if volumes, err := loader.LoadVolumesConfig(t.HopspacePath); err == nil {
		for name, dir := range volumes.Branches[key].Volumes {
			lines["HOP_VOLUME_"+strings.ToUpper(name)+"="+dir] = true
		}
	}
	return lines
}
