package hop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/state"
)

// `git hop add` can be ended at any point, by a signal or a power loss, so
// it does not rely on cleaning up. It holds a lock from before the checkout
// until the worktree is in hop.json. A lock file nobody holds is therefore
// what an add that died left behind: the worktree at its path, if there is
// one, is unfinished, and the next add of the same branch finishes it. The
// commands the add runs (git, package managers, hooks) hold the lock with
// it, so one that outlives it still counts as the add running.

// ErrAddRunning is returned by BeginAdd when another add is still working
// on the same worktree.
var ErrAddRunning = errors.New("another 'git hop add' is still working on it")

// AddRun is one add's claim on a worktree path.
type AddRun struct {
	lock *filelock.Lock
	// Unfinished says that an earlier add of this path died.
	Unfinished bool
}

// addLockPath is the lock file of an add of the worktree at worktreePath.
func addLockPath(hubPath, worktreePath string) string {
	sum := sha256.Sum256([]byte(state.ResolvePath(worktreePath)))
	return filepath.Join(RepairStateDir(hubPath), "adds", hex.EncodeToString(sum[:8])+".lock")
}

// BeginAdd claims worktreePath for an add in the hub at hubPath. End it with
// Finish or Leave; a run that dies leaves it as Leave does. On a filesystem
// other than the disk (tests) there is nothing to claim.
func BeginAdd(fs afero.Fs, hubPath, worktreePath string) (*AddRun, error) {
	if _, onDisk := fs.(*afero.OsFs); !onDisk {
		return &AddRun{lock: filelock.New("")}, nil
	}
	path := addLockPath(hubPath, worktreePath)
	left, _ := afero.Exists(fs, path)
	lock := filelock.New(path)
	ok, err := lock.TryAcquire()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAddRunning, worktreePath)
	}
	if err := lock.ShareWithChildren(); err != nil {
		return nil, errors.Join(err, lock.Release())
	}
	return &AddRun{lock: lock, Unfinished: left}, nil
}

// Finish drops the claim: nothing is left to finish at the path.
func (r *AddRun) Finish() error { return r.lock.Release() }

// Leave drops the claim and leaves the worktree marked unfinished.
func (r *AddRun) Leave() error { return r.lock.Leave() }

// UnfinishedAdd reports whether an add of worktreePath died before it was
// done. It only reads.
func UnfinishedAdd(fs afero.Fs, hubPath, worktreePath string) bool {
	path := addLockPath(hubPath, worktreePath)
	if exists, err := afero.Exists(fs, path); err != nil || !exists {
		return false
	}
	return !filelock.Held(path)
}

// AddRunning reports whether an add of worktreePath is under way. It only
// reads.
func AddRunning(hubPath, worktreePath string) bool {
	return filelock.Held(addLockPath(hubPath, worktreePath))
}
