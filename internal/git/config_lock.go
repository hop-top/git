package git

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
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

// WriteConfig runs write, which runs one git command that writes the shared
// config of the repository at dir, while no other git-hop run does, and
// again while git cannot lock the config. write must therefore be safe to
// run again after failing that way, and its error must hold git's stderr.
func WriteConfig(r CommandRunner, dir string, write func() error) error {
	common := commonDir(r, dir)
	deadline := time.Now().Add(configRetry)
	for pause := 10 * time.Millisecond; ; pause = min(pause*2, 200*time.Millisecond) {
		err := underConfigLock(common, write)
		if !isConfigLocked(err) {
			return err
		}
		if time.Now().After(deadline) {
			return configLockedError(common)
		}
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
	if errors.Is(err, ErrConfigLocked) {
		return false // already retried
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
	return fmt.Errorf("%w %s: %s.lock stayed for %s\n"+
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
	lock := filepath.Join(common, "config.lock")
	for deadline := time.Now().Add(configRetry); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Lstat(lock); err != nil {
			return nil
		}
		if time.Now().After(deadline) {
			return configLockedError(common)
		}
	}
}
