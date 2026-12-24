package services

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hop.top/git/internal/filelock"
)

// A clone is made in <git common dir>/git-hop-tmp: git never reports what
// is there, so a run that dies leaves nothing for git add -A, and it is
// usually on the worktrees' volume, so the clone can be renamed into one.
// Each run holds the lock <folder>.lock while its folder exists; a folder
// whose lock is free was left by a run that died.

func cargoTmpRoot(git StatusRunner, worktree string) (string, error) {
	common, err := git.RunInDir(worktree, "git", "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("failed to find the git directory of %s: %w", worktree, err)
	}
	common = strings.TrimSpace(common)
	if !filepath.IsAbs(common) {
		common = filepath.Join(worktree, common)
	}
	return filepath.Join(common, "git-hop-tmp"), nil
}

// newCargoTmp makes an empty folder in root. done removes what is left of
// it, and root once empty.
func newCargoTmp(root string) (dir string, done func(), err error) {
	// Another run's sweep can take a new lock file between its creation
	// and its locking; a new name is free of it.
	var lock *filelock.Lock
	for attempt := 1; ; attempt++ {
		dir = filepath.Join(root, fmt.Sprintf("target-%d-%d", os.Getpid(), time.Now().UnixNano()))
		lock = filelock.New(dir + ".lock")
		ok, err := lock.TryAcquire()
		if ok && err == nil {
			break
		}
		if attempt == 3 {
			return "", nil, fmt.Errorf("failed to lock %s: %w", dir, errors.Join(err, filelock.ErrBusy))
		}
	}
	done = func() {
		_ = removeTree(dir)
		_ = lock.Release()
		_ = os.Remove(root)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		done()
		return "", nil, err
	}
	return dir, done, nil
}

// sweepCargoTmp removes what runs that died left in root. Best effort.
func sweepCargoTmp(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(root, strings.TrimSuffix(e.Name(), ".lock"))
		lock := filelock.New(dir + ".lock")
		if ok, err := lock.TryAcquire(); err != nil || !ok {
			continue
		}
		_ = removeTree(dir)
		_ = lock.Release()
	}
	_ = os.Remove(root)
}

// removeTree is os.RemoveAll for a tree with read-only directories.
func removeTree(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
