package hop

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/filelock"
)

func TestBeginAdd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fs, path := afero.NewOsFs(), filepath.Join(t.TempDir(), "x")
	begin := func() func() {
		t.Helper()
		end, err := BeginAdd(fs, path)
		if err != nil {
			t.Fatal(err)
		}
		return end
	}

	end := begin()
	if !AddRunning(path) {
		t.Error("not running while under way")
	}
	if _, err := BeginAdd(fs, path); !errors.Is(err, ErrAddRunning) {
		t.Errorf("a second add: err = %v", err)
	}
	end()
	end()
	if AddRunning(path) {
		t.Error("running once ended")
	}

	// Files that adds which died left go with a later add, once old.
	dir := filepath.Dir(addLockPath(path))
	old, recent := filepath.Join(dir, "old.lock"), filepath.Join(dir, "recent.lock")
	for _, f := range []string{old, recent} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().Add(-2 * filelock.StaleTempAge)
	if err := os.Chtimes(old, before, before); err != nil {
		t.Fatal(err)
	}
	begin()()
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old lock file stays: %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("the recent lock file went: %v", err)
	}
}

// The mark is the worktree's: it moves with it, and another at the same path
// does not have it.
func TestAddStage(t *testing.T) {
	fs, repo := afero.NewOsFs(), t.TempDir()
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	stage := func(path string, want AddStage) {
		t.Helper()
		if got := AddStageOf(fs, repo, path); got != want {
			t.Errorf("stage of %s = %v, want %v", filepath.Base(path), got, want)
		}
	}
	set := func(path string, to AddStage) {
		t.Helper()
		if err := SetAddStage(fs, repo, path, to); err != nil {
			t.Fatal(err)
		}
	}
	x, y := filepath.Join(t.TempDir(), "x"), filepath.Join(t.TempDir(), "y")
	run("init", "-q")
	run("commit", "-q", "--allow-empty", "-m", "i")
	run("worktree", "add", "-q", "--lock", "--reason", AddLockReason, x)
	stage(x, AddCheckout)
	set(x, AddSetup)
	stage(x, AddSetup)
	set(x, AddCheckout)
	stage(x, AddCheckout)
	set(x, AddSetup)
	run("worktree", "move", x, y) // git refuses a locked one
	stage(y, AddSetup)
	run("worktree", "add", "-q", "--detach", x)
	stage(x, AddDone)
	set(y, AddDone)
	set(y, AddDone)
	stage(y, AddDone)

	run("worktree", "lock", "--reason", "mine", y)
	set(y, AddSetup)
	if reason, err := os.ReadFile(filepath.Join(worktreeGitDir(fs, repo, y), "locked")); err != nil || string(reason) != "mine\n" {
		t.Errorf("the user's lock: %q, %v", reason, err)
	}
	stage(repo, AddDone)
	stage(filepath.Join(repo, "none"), AddDone)
}
