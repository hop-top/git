package git

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
)

// git takes config.lock without waiting: of two commands writing a
// repository's shared config at the same moment, one fails. git-hop's own
// runs take turns under ConfigLockName, a lock in the git common directory,
// one per hub. Other programs (plain git, an editor's) know nothing of it,
// so a write git refused for config.lock is also tried again for a while.
//
// The lock is a leaf: it is held around one git command and no other lock
// is taken under it. Never hold it across a checkout, a prompt or a hook:
// `git worktree add` runs post-checkout, which may run git-hop.

// ConfigLockName is the lock file, in the git common directory.
const ConfigLockName = "git-hop-config.lock"

// ErrBranchKept reports a new branch left without its upstream, because it
// could not be deleted without losing what happened to it since.
var ErrBranchKept = errors.New("branch left without its upstream")

// ErrConfigLocked reports a config write that git kept refusing because
// config.lock stayed. git-hop never deletes that file.
var ErrConfigLocked = errors.New("could not lock config file")

var (
	// configRetry bounds the retries of a write git refused.
	configRetry = 10 * time.Second
	// configLockWait bounds the wait for another git-hop run's write,
	// which is one git command.
	configLockWait = 30 * time.Second
)

// abandoned holds, by git common directory, the config.lock this run has
// waited for in vain. It does not wait for that file twice: removing many
// branches would take that wait for each. A lock taken later is another
// file, and waited for.
var abandoned sync.Map // string to fs.FileInfo

// onConfigPause runs before each pause between two tries of a write, and
// onConfigWait once as a wait for config.lock starts. Tests replace them.
var (
	onConfigPause = func() {}
	onConfigWait  = func() {}
)

// lockInfo is the config.lock of common, nil when there is none.
func lockInfo(common string) fs.FileInfo {
	if common == "" {
		return nil
	}
	info, err := os.Lstat(filepath.Join(common, "config.lock"))
	if err != nil {
		return nil
	}
	return info
}

// gaveUp reports whether the config.lock there is the one this run has
// waited for in vain, and forgets that one once it is seen to be gone.
func gaveUp(common string) bool {
	was, ok := abandoned.Load(common)
	if !ok {
		return false
	}
	old, now := was.(fs.FileInfo), lockInfo(common)
	// The time too: a file system may give a new file the old one's number.
	if now != nil && os.SameFile(old, now) && old.ModTime().Equal(now.ModTime()) {
		return true
	}
	abandoned.Delete(common)
	return false
}

func giveUp(common string) error {
	if info := lockInfo(common); info != nil {
		abandoned.Store(common, info)
	}
	return configLockedError(common)
}

// WriteConfig runs write, which runs one git command that writes the shared
// config of the repository at dir, while no other git-hop run does, and
// again while git cannot lock the config. write must therefore be safe to
// run again after failing that way, and its error must hold git's stderr.
func WriteConfig(r CommandRunner, dir string, write func() error) error {
	return writeConfig(commonDir(r, dir), nil, write)
}

// writeConfig is WriteConfig for a write that must not even start while
// config.lock is there: blocked, asked only then and under the hub's lock,
// says whether this is such a time.
func writeConfig(common string, blocked func() bool, write func() error) error {
	var deadline time.Time // of the wait, from the first refusal
	for pause := 10 * time.Millisecond; ; pause = min(pause*2, 200*time.Millisecond) {
		waiting := false
		err := underConfigLock(common, func() error {
			if waiting = blocked != nil && lockInfo(common) != nil && blocked(); waiting {
				return nil
			}
			return write()
		})
		if err == nil && !waiting {
			abandoned.Delete(common)
			return nil
		}
		if err != nil && !isConfigLocked(err) {
			return err
		}
		switch {
		case gaveUp(common):
			return configLockedError(common)
		case deadline.IsZero():
			deadline = time.Now().Add(configRetry)
			onConfigWait()
		case !time.Now().Before(deadline):
			return giveUp(common)
		}
		onConfigPause()
		// Uneven, so that waiting runs do not all come back at once.
		time.Sleep(pause + rand.N(pause))
	}
}

// underConfigLock runs fn holding the hub's config lock. Without a git
// common directory, or on a file system that has no locks, it just runs fn.
func underConfigLock(common string, fn func() error) error {
	if common == "" {
		return fn()
	}
	ran := false
	guard := filelock.Guard{Path: filepath.Join(common, ConfigLockName), Timeout: configLockWait}
	err := guard.Do(afero.NewOsFs(), func() error {
		ran = true
		return fn()
	})
	if !ran && errors.Is(err, errors.ErrUnsupported) {
		return fn()
	}
	return err
}

// commonDir is the git common directory of the repository at dir, "" when
// git names none that is there.
func commonDir(r CommandRunner, dir string) string {
	out, err := r.RunInDir(dir, "git", "rev-parse", "--git-common-dir")
	out = strings.TrimSpace(out)
	if err != nil || out == "" {
		return ""
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	if info, err := os.Stat(out); err != nil || !info.IsDir() {
		return ""
	}
	return out
}

// isConfigLocked reports whether err is git failing to take a config.lock
// that is there. git names the reason after some of these messages only;
// any other reason than "File exists" is not one to wait out.
func isConfigLocked(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConfigLocked) || errors.Is(err, ErrBranchKept) {
		return false // already retried, or not to be
	}
	for line := range strings.Lines(err.Error()) {
		_, rest, found := strings.Cut(line, "could not lock config file ")
		if !found {
			continue
		}
		rest = strings.TrimRight(rest, " \r\n)")
		if strings.HasSuffix(rest, ": File exists") || !strings.Contains(rest, ": ") {
			return true
		}
	}
	return false
}

func configLockedError(common string) error {
	config := filepath.Join(common, "config")
	return fmt.Errorf("%w %s: %s.lock was in the way for %s\n"+
		"hint: another git command is writing the config, or one died; once none is, delete '%s.lock'",
		ErrConfigLocked, config, config, configRetry, config)
}

// awaitConfig waits, as long as a write is retried, for config.lock to go.
// It is for the commands that do part of their work and only then fail, or
// do not fail at all, on a locked config.
func awaitConfig(common string) error {
	if common == "" {
		return nil
	}
	there := func() bool { return lockInfo(common) != nil }
	if !there() {
		abandoned.Delete(common)
		return nil
	}
	if gaveUp(common) {
		return configLockedError(common)
	}
	onConfigWait()
	for deadline := time.Now().Add(configRetry); there(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return giveUp(common)
		}
	}
	return nil
}
