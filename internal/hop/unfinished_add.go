package hop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/output"
	"hop.top/git/internal/proc"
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
//   - from then on, the file addMark, which locks nothing.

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
// it is none.
func worktreeGitDir(fs afero.Fs, path string) string {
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
	return dir
}

func addLocked(fs afero.Fs, gitDir string) bool {
	reason, err := afero.ReadFile(fs, filepath.Join(gitDir, "locked"))
	return err == nil && strings.TrimSpace(string(reason)) == AddLockReason
}

// AddStageOf returns how far the add of the worktree at path got, whether or
// not one is still at it (AddRunning). It only reads.
func AddStageOf(fs afero.Fs, path string) AddStage {
	dir := worktreeGitDir(fs, path)
	if dir == "" {
		return AddDone
	}
	if marked, _ := afero.Exists(fs, filepath.Join(dir, addMark)); marked {
		return AddSetup
	}
	if addLocked(fs, dir) {
		return AddCheckout
	}
	return AddDone
}

// SetAddStage marks the worktree at path as at stage, which is AddSetup or
// AddDone.
func SetAddStage(fs afero.Fs, path string, stage AddStage) error {
	dir := worktreeGitDir(fs, path)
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
	if err := afero.WriteFile(fs, mark, nil, 0o644); err != nil {
		return err
	}
	if addLocked(fs, dir) {
		return fs.Remove(filepath.Join(dir, "locked"))
	}
	return nil
}

// UnfinishedAddNotice says that the worktree at path, on branch, is not
// finished and what finishes it; "" when it is.
func UnfinishedAddNotice(fs afero.Fs, path, branch string) string {
	switch {
	case AddStageOf(fs, path) == AddDone:
		return ""
	case AddRunning(path) != nil:
		return fmt.Sprintf("'git hop add' is still working on the worktree at %s", path)
	case branch == "":
		return fmt.Sprintf("an interrupted 'git hop add' left the worktree at %s unfinished; run it again to finish it", path)
	}
	return fmt.Sprintf("an interrupted 'git hop add' left the worktree at %s unfinished; run 'git hop add %s' again to finish it", path, branch)
}

// ErrAddRunning is why an add is refused while another works on the same
// worktree.
var ErrAddRunning = errors.New("another 'git hop add' is still working on it")

// AddRun is one add's claim on a worktree path: a lock file, which notes the
// command the add is waiting for. That command may outlive an add that is
// killed, and counts as the add running; what it leaves behind, such as a
// daemon, does not. The lock says nothing about the worktree being finished.
type AddRun struct {
	lock *filelock.Lock
	stop func()
}

// addLockPath is the lock file of an add of the worktree at path.
func addLockPath(path string) string {
	sum := sha256.Sum256([]byte(state.ResolvePath(path)))
	return filepath.Join(stateDir(), "adds", hex.EncodeToString(sum[:8])+".lock")
}

// BeginAdd claims path for an add; the error is ErrAddRunning. Where no lock
// can be taken it warns and goes on without.
func BeginAdd(fs afero.Fs, path string) (*AddRun, error) {
	if _, onDisk := fs.(*afero.OsFs); !onDisk {
		return &AddRun{}, nil
	}
	file := addLockPath(path)
	sweepAddLocks(fs, filepath.Dir(file))
	lock := filelock.New(file)
	ok, err := lock.TryAcquire()
	if err != nil {
		output.Warn("cannot lock %s (%v): do not add the same worktree twice at the same time", file, err)
		return &AddRun{}, nil
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAddRunning, path)
	}
	if err := leftRunning(file, path); err != nil {
		return nil, errors.Join(err, lock.Leave())
	}
	run := &AddRun{lock: lock}
	run.stop = proc.Watch(func(id proc.ID) {
		_ = lock.Note(fmt.Sprintf("%d %s %s", id.PID, id.Started, id.Name))
	})
	return run, nil
}

// End drops the claim. Calling it again does nothing.
func (r *AddRun) End() error {
	if r.lock == nil {
		return nil
	}
	r.stop()
	return r.lock.Release()
}

// AddRunning returns ErrAddRunning, saying more, while an add of the
// worktree at path is under way, or a command that one that died was waiting
// for. It only reads.
func AddRunning(path string) error {
	file := addLockPath(path)
	if held, err := filelock.Probe(file); err == nil && held {
		return fmt.Errorf("%w: %s", ErrAddRunning, path)
	}
	return leftRunning(file, path)
}

// leftRunning is the error for the command noted in file, if it still runs.
func leftRunning(file, path string) error {
	fields := strings.SplitN(filelock.ReadNote(file), " ", 3)
	if len(fields) != 3 {
		return nil
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || !proc.Alive(proc.ID{PID: pid, Started: fields[1]}) {
		return nil
	}
	return fmt.Errorf("%w: %s\nhint: it was cut off, and its command '%s' (process %d) has not ended; wait for it, or end it with 'kill %d'",
		ErrAddRunning, path, fields[2], pid, pid)
}

// sweepAddLocks removes the lock files that adds which died left in dir an
// hour ago or more.
func sweepAddLocks(fs afero.Fs, dir string) {
	isLock := func(name string) bool { return strings.HasSuffix(name, ".lock") }
	stale, _ := filelock.StaleFiles(fs, dir, isLock, time.Now().Add(-filelock.StaleTempAge))
	for _, file := range stale {
		lock := filelock.New(file)
		if ok, err := lock.TryAcquire(); err != nil || !ok {
			continue
		}
		if leftRunning(file, "") != nil {
			_ = lock.Leave()
			continue
		}
		_ = lock.Release()
	}
}
