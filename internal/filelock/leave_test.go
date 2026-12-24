package filelock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLeave_KeepsTheFileUnheld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "l.lock")
	l := New(path)
	if err := l.Note("x"); err == nil {
		t.Error("a note without the lock")
	}
	if ok, err := l.TryAcquire(); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	for _, note := range []string{"a long one", "short"} {
		if err := l.Note(note); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Leave(); err != nil {
		t.Fatal(err)
	}
	if got := ReadNote(path); got != "short" {
		t.Errorf("note = %q", got)
	}
	if Held(path) {
		t.Error("the lock is still held")
	}
	if err := New(path).Leave(); err != nil {
		t.Errorf("Leave without the lock: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := ReadNote(path); got != "" {
		t.Errorf("note of no file = %q", got)
	}
}
