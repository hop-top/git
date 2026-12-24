package hop

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
)

func TestBeginAdd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fs, hub := afero.NewOsFs(), t.TempDir()
	path := filepath.Join(hub, "hops", "x")
	begin := func(unfinished bool) *AddRun {
		t.Helper()
		run, err := BeginAdd(fs, hub, path)
		if err != nil {
			t.Fatal(err)
		}
		if run.Unfinished != unfinished {
			t.Errorf("Unfinished = %v, want %v", run.Unfinished, unfinished)
		}
		return run
	}
	check := func(when string, running, unfinished bool) {
		t.Helper()
		if got := AddRunning(hub, path); got != running {
			t.Errorf("%s: AddRunning = %v", when, got)
		}
		if got := UnfinishedAdd(fs, hub, path); got != unfinished {
			t.Errorf("%s: UnfinishedAdd = %v", when, got)
		}
	}

	check("before", false, false)
	run := begin(false)
	check("under way", true, false)
	if _, err := BeginAdd(fs, hub, path); !errors.Is(err, ErrAddRunning) {
		t.Errorf("a second add: err = %v", err)
	}
	if other, err := BeginAdd(fs, hub, path+"y"); err != nil {
		t.Errorf("an add of another worktree: %v", err)
	} else if err := other.Finish(); err != nil {
		t.Error(err)
	}
	if err := run.Leave(); err != nil {
		t.Fatal(err)
	}
	check("cut off", false, true)
	if err := begin(true).Finish(); err != nil {
		t.Fatal(err)
	}
	check("finished", false, false)
	if err := begin(false).Finish(); err != nil {
		t.Fatal(err)
	}
}
