package filelock

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func acquired(t *testing.T, path string) *Lock {
	t.Helper()
	l := New(path)
	if ok, err := l.TryAcquire(); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	return l
}

func TestLeave_KeepsTheFileUnheld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.lock")
	if err := acquired(t, path).Leave(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the lock file is gone: %v", err)
	}
	if Held(path) {
		t.Error("the lock is still held")
	}
	if err := New(path).Leave(); err != nil {
		t.Errorf("Leave without the lock: %v", err)
	}
}

func TestShareWithChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a lock is not shared with children on Windows")
	}
	if err := New("x").ShareWithChildren(); err == nil {
		t.Error("sharing a lock that is not held succeeded")
	}
	path := filepath.Join(t.TempDir(), "l.lock")
	child := func() (end func()) {
		c := exec.Command("cat")
		in, err := c.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return func() { _ = in.Close(); _ = c.Wait() }
	}

	// Closing the file without unlocking is what dying does.
	l := acquired(t, path)
	if err := l.ShareWithChildren(); err != nil {
		t.Fatal(err)
	}
	end := child()
	_ = l.file.Close()
	if !Held(path) {
		t.Error("the lock ended with its holder while a child runs")
	}
	end()
	if Held(path) {
		t.Error("the lock outlived the child")
	}

	l = acquired(t, path)
	if err := l.ShareWithChildren(); err != nil {
		t.Fatal(err)
	}
	defer child()()
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	if other := New(path); true {
		if ok, err := other.TryAcquire(); !ok || err != nil {
			t.Errorf("a child still holds a released lock: %v, %v", ok, err)
		}
		_ = other.Release()
	}
}
