package services

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/spf13/afero"
	"hop.top/git/internal/git"
)

// Nothing of an entry whose copy fails is put in place, and the others are.
func TestCopyIgnored_FailedEntryIsNotPlaced(t *testing.T) {
	if os.Getuid() <= 0 {
		t.Skip("root reads every file")
	}
	src, dst := ignoredRepo(t, map[string]string{".gitignore": "cache/\nok\n", "cache/a": "a", "cache/b": "b", "ok": "x"})
	if err := os.Chmod(filepath.Join(src, "cache", "b"), 0); err != nil {
		t.Fatal(err)
	}
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got := tree(t, dst); !reflect.DeepEqual(got, []string{"ok"}) {
		t.Errorf("in place: %q", got)
	}
	if len(res.Warnings) != 1 || !reflect.DeepEqual(res.Copied, []string{"ok"}) {
		t.Errorf("warnings = %q, copied = %q", res.Warnings, res.Copied)
	}
}

// What a copy that was cut off left is swept, never what only
// has its name, and never copied from the worktree it is in.
func TestCopyIgnored_StageLeftBehind(t *testing.T) {
	left, users := stagePrefix+"1", stagePrefix+"mine"
	src, dst := ignoredRepo(t, map[string]string{".gitignore": "ok\n", "ok": "x",
		left + "/.gitignore": stageIgnore, left + "/entry/half": "x"})
	for name, content := range map[string]string{left + "/.gitignore": stageIgnore, left + "/entry/half": "x", users + "/file": "x"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	SweepCopyStage(afero.NewOsFs(), dst)
	if _, err := CopyIgnored(afero.NewOsFs(), git.New(), src, dst, IgnoredCopyOptions{}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !reflect.DeepEqual(names, []string{users, "ok"}) {
		t.Errorf("worktree holds %q", names)
	}
}
