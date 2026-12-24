package git

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func ignoreRepo(t *testing.T, gitignore string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := filepath.Join(root, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New().RunInDir(dir, "git", "init", "-q"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// One record per path, in order, nothing quoted and no name read as anything
// but a name.
func TestCheckIgnore(t *testing.T) {
	dir := ignoreRepo(t, "*.log\n!keep.log\nsp ace\né:1:x\n")
	paths := []string{"a.log", "keep.log", "plain", "sp ace", "é:1:x", ":(x)", ":!a", "new\nline.log"}
	got, err := New().CheckIgnore(dir, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := []IgnoreMatch{
		{".gitignore", 1, "*.log"},
		{".gitignore", 2, "!keep.log"},
		{},
		{".gitignore", 3, "sp ace"},
		{".gitignore", 4, "é:1:x"},
		{},
		{},
		{".gitignore", 1, "*.log"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// git exits 1 when no path matches: an answer, not a failure.
func TestCheckIgnore_NothingMatches(t *testing.T) {
	got, err := New().CheckIgnore(ignoreRepo(t, ""), []string{"a", "b"})
	if err != nil || !reflect.DeepEqual(got, []IgnoreMatch{{}, {}}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestCheckIgnore_FailureIsShort(t *testing.T) {
	dir := ignoreRepo(t, "")
	paths := []string{"../outside"}
	for i := 0; i < 1000; i++ {
		paths = append(paths, "some-path")
	}
	_, err := New().CheckIgnore(dir, paths)
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exit status 128") || !strings.Contains(msg, "outside repository") {
		t.Errorf("error %q lacks the status or git's reason", msg)
	}
	if strings.Contains(msg, "some-path") || len(msg) > 400 {
		t.Errorf("error is not short: %d bytes", len(msg))
	}
}

func TestCheckIgnore_Timeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script for git")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func(d time.Duration) { ignoreTimeout = d }(ignoreTimeout)
	ignoreTimeout = 200 * time.Millisecond

	start := time.Now()
	_, err := New().CheckIgnore(t.TempDir(), []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "timed out after 200ms") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("call was not cut off: %s", time.Since(start))
	}
}

func TestIgnoreFiles(t *testing.T) {
	dir := ignoreRepo(t, "")
	config := os.Getenv("XDG_CONFIG_HOME")
	want := []string{filepath.Join(dir, ".git", "info", "exclude"), filepath.Join(config, "git", "ignore")}
	got, err := New().IgnoreFiles(dir)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("unset: got %q, %v, want %q", got, err, want)
	}

	if _, err := New().RunInDir(dir, "git", "config", "core.excludesFile", "~/mine"); err != nil {
		t.Fatal(err)
	}
	want[1] = filepath.Join(os.Getenv("HOME"), "mine")
	got, err = New().IgnoreFiles(dir)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("set: got %q, %v, want %q", got, err, want)
	}
}
