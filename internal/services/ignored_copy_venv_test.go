package services

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/spf13/afero"
)

// A virtual environment holds absolute paths, so it is never copied into
// another worktree, whether the ignored entry is one or merely holds one.
func TestCopyIgnored_SkipsVirtualEnvironments(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, name := range []string{".venv/pyvenv.cfg", ".venv/bin/pip", "tools/env/pyvenv.cfg", "tools/env/x", "tools/keep"} {
		path := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g := &fakeIgnoredGit{out: "!! .venv/\n!! tools/"}
	want := []IgnoredSkip{{Path: ".venv", Reason: SkipVenv}, {Path: filepath.Join("tools", "env"), Reason: SkipVenv}}

	preview, err := CopyIgnored(afero.NewOsFs(), g, src, dst, IgnoredCopyOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(preview.Skipped, want) {
		t.Errorf("dry run skipped = %+v", preview.Skipped)
	}

	res, err := CopyIgnored(afero.NewOsFs(), g, src, dst, IgnoredCopyOptions{})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{".venv", "tools/env"} {
		if _, err := os.Lstat(filepath.Join(dst, name)); err == nil {
			t.Errorf("%s was copied", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "tools", "keep")); err != nil {
		t.Errorf("tools/keep not copied: %v", err)
	}
	if !reflect.DeepEqual(res.Skipped, want) {
		t.Errorf("skipped = %+v", res.Skipped)
	}
}
