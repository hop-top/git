package filelock

import (
	"os"
	"path/filepath"
	"testing"
)

// Borrow takes another program's lock file as it is: it must neither
// create one nor remove it on release.
func TestBorrow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".cargo-lock")

	release, ok, err := Borrow(path)
	if err != nil || !ok {
		t.Fatalf("Borrow of a missing file: ok=%v err=%v", ok, err)
	}
	release()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Borrow created the file: %v", err)
	}

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	release, ok, err = Borrow(path)
	if err != nil || !ok {
		t.Fatalf("Borrow: ok=%v err=%v", ok, err)
	}
	// Held asks for the lock exclusively, as the owner's writer does.
	if !Held(path) {
		t.Fatal("the borrowed lock does not keep an exclusive holder out")
	}
	// Borrowers only read, so they share it.
	again, ok, err := Borrow(path)
	if err != nil || !ok {
		t.Fatalf("second Borrow: ok=%v err=%v", ok, err)
	}
	release()
	if !Held(path) {
		t.Fatal("one borrower releasing dropped the other's hold")
	}
	again()
	if Held(path) {
		t.Fatal("still held after release")
	}

	writer := New(path)
	if ok, err := writer.TryAcquire(); err != nil || !ok {
		t.Fatalf("TryAcquire: ok=%v err=%v", ok, err)
	}
	if _, ok, err := Borrow(path); err != nil || ok {
		t.Fatalf("Borrow of a lock held exclusively: ok=%v err=%v", ok, err)
	}
	// Release removes a Lock's file; put it back for the check below.
	if err := writer.Release(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	release, ok, err = Borrow(path)
	if err != nil || !ok {
		t.Fatalf("Borrow: ok=%v err=%v", ok, err)
	}
	release()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("release removed the file: %v", err)
	}
}
