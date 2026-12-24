package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	slashpath "path"
	"path/filepath"
	"slices"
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
// same branch finds it marked unfinished (hop.AddStageOf) and runs the steps
// after the checkout again, each of which leaves what is already done alone.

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
	return reason == hop.AddLockReason && !hop.AddRunning(path)
}

// unlockUnfinished drops git's lock of the worktree at path, whose folder is
// gone, when a killed checkout left it there.
func unlockUnfinished(g git.GitInterface, gitDir, path string) {
	if reason, locked := gitWorktreeLock(g, gitDir, path); !locked || !leftByAdd(reason, path) {
		return
	}
	if _, err := g.RunInDir(gitDir, "git", "worktree", "unlock", path); err != nil {
		output.Warn("could not unlock the unfinished worktree at %s: %v", path, err)
	}
}

// unlockForRemoval drops git's lock of the worktree at path when a killed
// checkout left it there. The worktree stays marked, for a removal that fails.
func unlockForRemoval(fs afero.Fs, g git.GitInterface, gitDir, path string) error {
	if reason, locked := gitWorktreeLock(g, gitDir, path); !locked || !leftByAdd(reason, path) {
		return nil
	}
	if there, _ := afero.DirExists(fs, path); !there {
		unlockUnfinished(g, gitDir, path)
		return nil
	}
	return hop.SetAddStage(fs, gitDir, path, hop.AddCheckout)
}

// moveLeftover returns what moves the folder at path to the trash, for an add
// of a path where one died before: interrupted, git removes its record of the
// worktree and can leave some of the folder. It returns nil when what is there
// is not that: a file, an empty folder, a symlink, or a worktree or repository
// of any git.
func moveLeftover(fs afero.Fs, g git.GitInterface, path string) func(string) (func(), error) {
	if isDir, err := afero.DirExists(fs, path); err != nil || !isDir || emptyOrGone(fs, path) {
		return nil
	}
	if links, ok := fs.(afero.LinkReader); ok {
		if _, err := links.ReadlinkIfPossible(path); err == nil {
			return nil
		}
	}
	if _, known := worktreeRepository(g, path); known {
		return nil
	}
	return func(path string) (func(), error) {
		dest, putBack, err := services.NewTrash(fs).MoveWhole(path)
		if err != nil {
			return nil, leftoverStays(path, err)
		}
		output.Warn("moved the folder an interrupted add left at %s to %s", path, dest)
		return func() {
			if err := putBack(); err != nil {
				output.Warn("could not put %s back: %v", path, err)
				return
			}
			output.Warn("put %s back", path)
		}, nil
	}
}

func leftoverStays(path string, cause error) error {
	return fmt.Errorf("cannot move the folder an interrupted add left at '%s' to the trash: %w\n"+
		"hint: move it away, then add again", path, cause)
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
// missing files are written, and nothing staged is changed.
func finishCheckout(fs afero.Fs, g git.GitInterface, path string) error {
	gitDir, err := g.RunInDir(path, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	if err := checkoutEnded(fs, g, gitDir, path); err != nil {
		return err
	}
	indexed, err := afero.Exists(fs, filepath.Join(gitDir, "index"))
	if err != nil {
		return err
	}
	if indexed {
		err = addToIndex(fs, g, gitDir, path)
	} else if err = fs.Remove(filepath.Join(gitDir, "index.lock")); err == nil || errors.Is(err, os.ErrNotExist) {
		_, err = g.RunInDir(path, "git", "reset", "--quiet")
	}
	if err != nil {
		return err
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

// addToIndex adds the branch's files that the index of a killed checkout
// lacks, but for those in the way of a file staged. A complete index is left
// alone: what it lacks was staged as deleted. git writes ORIG_HEAD once the
// index is complete. What stays out is named.
func addToIndex(fs afero.Fs, g git.GitInterface, gitDir, path string) error {
	lacks, err := listFiles(g, path, "diff", "--cached", "--no-renames", "--name-only", "--diff-filter=D")
	if err != nil || len(lacks) == 0 {
		return err
	}
	if complete, err := afero.Exists(fs, filepath.Join(gitDir, "ORIG_HEAD")); err != nil {
		return err
	} else if complete {
		output.Warn("staged as deleted, and left so: %s", someFiles(lacks))
		return nil
	}
	entries, err := listFiles(g, path, "ls-files")
	if err != nil {
		return err
	}
	files, folders := map[string]bool{}, map[string]bool{}
	for _, file := range entries {
		files[file] = true
		for dir := slashpath.Dir(file); dir != "."; dir = slashpath.Dir(dir) {
			folders[dir] = true
		}
	}
	var add, blocked []string
	for _, file := range lacks {
		clash := folders[file]
		for dir := slashpath.Dir(file); dir != "."; dir = slashpath.Dir(dir) {
			clash = clash || files[dir]
		}
		if clash {
			blocked = append(blocked, file)
		} else {
			add = append(add, file)
		}
	}
	for some := range slices.Chunk(add, 200) {
		args := append([]string{"--literal-pathspecs", "reset", "--quiet", "HEAD", "--"}, some...)
		if _, err := g.RunInDir(path, "git", args...); err != nil {
			return err
		}
	}
	if len(add) > 0 {
		output.Warn("the checkout was cut off before these files were in the index, and they are now: %s", someFiles(add))
	}
	if len(blocked) > 0 {
		output.Warn("not checked out, for the files staged in their place: %s", someFiles(blocked))
	}
	return nil
}

// checkoutEnded refuses to go on while the git that an add started for the
// worktree at path outlives it: that git deletes the worktree in the end, when
// it cannot tell git-hop that it is done. Its command line names the lock's
// reason. The one it runs to write the files names no path, so with the index
// still locked any such git counts.
func checkoutEnded(fs afero.Fs, g git.GitInterface, gitDir, path string) error {
	lock := filepath.Join(gitDir, "index.lock")
	locked, err := afero.Exists(fs, lock)
	if err != nil {
		return err
	}
	list, err := g.Run("ps", "-A", "-ww", "-o", "args=")
	if err != nil {
		if locked {
			return fmt.Errorf("cannot tell whether git is still checking out '%s' (%v)\n"+
				"hint: once none is, delete '%s' and try again", path, err, lock)
		}
		return nil
	}
	names := func(arg string) bool { return filepath.IsAbs(arg) && state.SamePath(arg, path) }
	for _, line := range strings.Split(list, "\n") {
		line = strings.TrimSpace(line)
		add := strings.Contains(line, hop.AddLockReason) &&
			(strings.Contains(line+" ", " "+path+" ") || slices.ContainsFunc(strings.Fields(line), names))
		if add || locked && strings.Contains(line, "reset --hard --no-recurse-submodules") {
			return fmt.Errorf("git is still checking out '%s' for an add that was killed; try again once it has ended", path)
		}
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
	// The source may be the unfinished worktree itself, or unknown.
	if source != "" && !state.SamePath(source, t.Root) {
		if copied, err := afero.ReadFile(fs, filepath.Join(source, ".env")); err == nil && bytes.Equal(copied, data) {
			return nil
		}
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
