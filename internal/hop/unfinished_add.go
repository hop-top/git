package hop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/output"
	"hop.top/git/internal/state"
)

// `git hop add` can be ended at any point, by a signal or a power loss, so
// it does not rely on cleaning up: a worktree is marked unfinished until the
// add is done with it, and the next add of the branch finishes it. The mark
// is in git's directory for the worktree (<repository>/worktrees/<id>), so it
// is that worktree's alone and goes and moves with it:
//
//   - during the checkout, AddLockReason in git's own lock of the worktree,
//     which `git worktree add --lock` sets before it writes a file. git
//     before 2.33 cannot; a checkout killed there is not recognised;
//   - from then on, the file addMark, which locks nothing and says the stage.

// AddLockReason is the reason of the lock a worktree has during its checkout.
const AddLockReason = "git hop add has not finished the checkout"

const addMark = "git-hop-add"

// AddStage is how far the add of a worktree got.
type AddStage int

const (
	AddDone     AddStage = iota // finished, or not made by an add
	AddCheckout                 // git was checking it out
	AddSetup                    // checked out, and not set up and recorded
)

// worktreeGitDir is git's directory for the linked worktree at path, "" when
// it is none. The one its .git file names is gone once the hub was moved, and
// is then the one of that name in the hub.
func worktreeGitDir(fs afero.Fs, hubPath, path string) string {
	data, err := afero.ReadFile(fs, filepath.Join(path, ".git"))
	if err != nil {
		return ""
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok {
		return ""
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	id := filepath.Base(dir)
	for _, dir := range []string{dir, filepath.Join(hubPath, "worktrees", id), filepath.Join(hubPath, ".git", "worktrees", id)} {
		if there, _ := afero.DirExists(fs, dir); there {
			return dir
		}
	}
	return ""
}

func addLocked(fs afero.Fs, gitDir string) bool {
	reason, err := afero.ReadFile(fs, filepath.Join(gitDir, "locked"))
	return err == nil && strings.TrimSpace(string(reason)) == AddLockReason
}

// markCheckout is what addMark says of a worktree whose checkout was killed,
// once git's lock is off it.
const markCheckout = "checkout\n"

// AddStageOf returns how far the add of the worktree at path, of the hub at
// hubPath, got, whether or not one is still at it (AddRunning). It only reads.
func AddStageOf(fs afero.Fs, hubPath, path string) AddStage {
	dir := worktreeGitDir(fs, hubPath, path)
	if dir == "" {
		return AddDone
	}
	switch mark, err := afero.ReadFile(fs, filepath.Join(dir, addMark)); {
	case err == nil && string(mark) == markCheckout:
		return AddCheckout
	case err == nil:
		return AddSetup
	case addLocked(fs, dir):
		return AddCheckout
	}
	return AddDone
}

// SetAddStage marks the worktree at path as at stage, and takes the lock of
// its checkout off it.
func SetAddStage(fs afero.Fs, hubPath, path string, stage AddStage) error {
	dir := worktreeGitDir(fs, hubPath, path)
	if dir == "" {
		return nil
	}
	mark := filepath.Join(dir, addMark)
	if stage == AddDone {
		if marked, err := afero.Exists(fs, mark); err != nil || !marked {
			return err
		}
		return fs.Remove(mark)
	}
	says := ""
	if stage == AddCheckout {
		says = markCheckout
	}
	if err := afero.WriteFile(fs, mark, []byte(says), 0o644); err != nil {
		return err
	}
	if addLocked(fs, dir) {
		return fs.Remove(filepath.Join(dir, "locked"))
	}
	return nil
}

// UnfinishedAddNotice says that the worktree at path, on branch, is not
// finished and what finishes it; "" when it is.
func UnfinishedAddNotice(fs afero.Fs, hubPath, path, branch string) string {
	switch {
	case AddStageOf(fs, hubPath, path) == AddDone:
		return ""
	case AddRunning(path):
		return fmt.Sprintf("'git hop add' is still working on the worktree at %s", path)
	case branch == "":
		return fmt.Sprintf("an interrupted 'git hop add' left the worktree at %s unfinished; run it again to finish it", path)
	}
	return fmt.Sprintf("an interrupted 'git hop add' left the worktree at %s unfinished; run 'git hop add %s' again to finish it", path, branch)
}

// ErrAddRunning is why an add is refused while another works on the same
// worktree.
var ErrAddRunning = errors.New("another 'git hop add' is still working on it")

// addLockPath is the lock file of an add of the worktree at path. It is held
// while the add runs, and says the path from when git is about to make the
// worktree. One that does and that nobody holds is what an add that died left;
// it stays for as long as there is something at the path.
func addLockPath(path string) string {
	sum := sha256.Sum256([]byte(state.ResolvePath(path)))
	return filepath.Join(stateDir(), "adds", hex.EncodeToString(sum[:8])+".lock")
}

// AddRun is one add's claim on a worktree path.
type AddRun struct {
	// Died says that an earlier add of the path died, and something is there.
	Died bool

	fs         afero.Fs
	lock       *filelock.Lock
	file, path string
}

// BeginAdd claims path for an add; the error is ErrAddRunning. Where no lock
// can be taken it warns and goes on without.
func BeginAdd(fs afero.Fs, path string) (*AddRun, error) {
	if _, onDisk := fs.(*afero.OsFs); !onDisk {
		return &AddRun{}, nil
	}
	file := addLockPath(path)
	there, _ := afero.Exists(fs, path)
	run := &AddRun{Died: there && AddDied(fs, path), fs: fs, lock: filelock.New(file), file: file, path: path}
	SweepAdds(fs, filelock.StaleTempAge)
	ok, err := run.lock.TryAcquire()
	if err != nil {
		output.Warn("cannot lock %s (%v): do not add the same worktree twice at the same time", file, err)
		return &AddRun{}, nil
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAddRunning, path)
	}
	if !run.Died {
		run.note("") // what is put at the path from now on is not an add's
	}
	return run, nil
}

// Creating notes that git is about to make the worktree.
func (r *AddRun) Creating() {
	if r.lock != nil {
		r.note(r.path)
	}
}

func (r *AddRun) note(path string) { _ = afero.WriteFile(r.fs, r.file, []byte(path), 0o644) }

// End drops the claim. An add that did not finish what one that died left
// leaves the lock file that says so. Calling it again does nothing.
func (r *AddRun) End(finished bool) {
	if r.lock == nil {
		return
	}
	_ = r.lock.Release()
	r.lock = nil
	if there, _ := afero.Exists(r.fs, r.path); there && r.Died && !finished {
		r.note(r.path)
	}
}

// AddRunning reports whether an add of the worktree at path is under way. It
// only reads.
func AddRunning(path string) bool {
	held, err := filelock.Probe(addLockPath(path))
	return err == nil && held
}

// AddDied reports whether an add died that had git make the worktree at path.
// It only reads.
func AddDied(fs afero.Fs, path string) bool {
	file := addLockPath(path)
	says, err := afero.ReadFile(fs, file)
	if err != nil || len(says) == 0 {
		return false
	}
	held, err := filelock.Probe(file)
	return err == nil && !held
}

// ForgetAdd drops what an add that died left to say so, once the worktree at
// path is removed.
func ForgetAdd(fs afero.Fs, path string) {
	if AddDied(fs, path) {
		dropAddLock(addLockPath(path))
	}
}

// dropAddLock removes a lock file, unless an add holds it.
func dropAddLock(file string) {
	lock := filelock.New(file)
	if ok, err := lock.TryAcquire(); ok && err == nil {
		_ = lock.Release()
	}
}

// SweepAdds removes the lock files that adds which died left at least age ago,
// unless there still is something at the path.
func SweepAdds(fs afero.Fs, age time.Duration) {
	dir := filepath.Dir(addLockPath(""))
	isLock := func(name string) bool { return strings.HasSuffix(name, ".lock") }
	stale, _ := filelock.StaleFiles(fs, dir, isLock, time.Now().Add(-age))
	for _, file := range stale {
		path, err := afero.ReadFile(fs, file)
		if err != nil {
			continue
		}
		if there, err := afero.Exists(fs, string(path)); err != nil || there && len(path) > 0 {
			continue
		}
		dropAddLock(file)
	}
}
