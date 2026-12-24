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
	begin := func(died bool) *AddRun {
		t.Helper()
		run, err := BeginAdd(fs, path)
		if err != nil {
			t.Fatal(err)
		}
		if run.Died != died {
			t.Errorf("Died = %v, want %v", run.Died, died)
		}
		return run
	}
	state := func(when string, running, died bool) {
		t.Helper()
		if AddRunning(path) != running || AddDied(fs, path) != died {
			t.Errorf("%s: running %v, died %v", when, AddRunning(path), AddDied(fs, path))
		}
	}

	run := begin(false)
	state("under way", true, false)
	if _, err := BeginAdd(fs, path); !errors.Is(err, ErrAddRunning) {
		t.Errorf("a second add: err = %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	run.End(false)
	run.End(false)
	state("refused", false, false)

	// What dying does: the lock goes, its file stays.
	die := func() {
		t.Helper()
		if err := os.WriteFile(addLockPath(path), []byte(path), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	die()
	state("cut off", false, true)
	begin(true).End(false)
	state("refused after that", false, true)
	begin(true).End(true)
	state("finished", false, false)
	die()
	run = begin(true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run.End(false)
	state("nothing there any more", false, false)
	die()
	run = begin(false) // nor is what is put there from now on an add's
	state("died before git made it, under way", true, false)
	if says, err := os.ReadFile(addLockPath(path)); err != nil || len(says) != 0 {
		t.Errorf("lock file says %q, %v before git makes the worktree", says, err)
	}
	run.Creating()
	if says, err := os.ReadFile(addLockPath(path)); err != nil || string(says) != path {
		t.Errorf("lock file says %q, %v once it does", says, err)
	}
	run.End(true)

	// Old files go with a later add, unless there is something at the path.
	dir, here := filepath.Dir(addLockPath(path)), t.TempDir()
	before := time.Now().Add(-2 * filelock.StaleTempAge)
	for name, content := range map[string]string{"gone": path + "-gone", "here": here, "none": "", "recent": path + "-gone"} {
		file := filepath.Join(dir, name+".lock")
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if name != "recent" {
			if err := os.Chtimes(file, before, before); err != nil {
				t.Fatal(err)
			}
		}
	}
	begin(false).End(true)
	left, err := filepath.Glob(filepath.Join(dir, "*.lock"))
	if err != nil || len(left) != 2 || filepath.Base(left[0]) != "here.lock" || filepath.Base(left[1]) != "recent.lock" {
		t.Errorf("left: %v, %v", left, err)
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
