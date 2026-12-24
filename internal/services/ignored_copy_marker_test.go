package services

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
)

// markerFixture builds a source worktree whose .gitignore is the given
// text, plus the ignored entries named in files, and wires a fake git that
// lists entries as ignored.
func markerFixture(t *testing.T, gitignore string, files map[string]string, entries ...string) (afero.Fs, string, string, *fakeIgnoredGit) {
	t.Helper()
	files[".gitignore"] = gitignore
	fs, src, dst := newCopyFixture(t, files)

	var status []string
	for _, p := range entries {
		status = append(status, "!! "+p)
	}
	g := &fakeIgnoredGit{out: strings.Join(status, "\n")}
	return fs, src, dst, g
}

// The marker on the comment line directly above a pattern excludes every
// entry that pattern ignores. Entries decided by unmarked patterns still
// copy — the marker is per rule, not per file.
func TestCopyIgnored_MarkedPatternSkipsItsEntries(t *testing.T) {
	gitignore := strings.Join([]string{
		"# local task state, hub-owned",
		IgnoredCopyMarker,
		".scratch/",
		".env",
		"",
		"#-hop-# build output",
		"dist/",
	}, "\n")
	fs, src, dst, g := markerFixture(t, gitignore, map[string]string{
		".scratch/db.sqlite": "x",
		".env":               "SECRET=1\n",
		"dist/app.js":        "js",
	}, ".scratch", ".env", "dist")

	res, err := CopyIgnored(fs, g, src, dst, IgnoredCopyOptions{})
	if err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}

	for _, rel := range []string{".scratch/db.sqlite", "dist/app.js"} {
		if exists, _ := afero.Exists(fs, filepath.Join(dst, rel)); exists {
			t.Errorf("%s was copied despite its ignore rule carrying %s", rel, IgnoredCopyMarker)
		}
	}
	if exists, _ := afero.Exists(fs, filepath.Join(dst, ".env")); !exists {
		t.Error(".env not copied; an unmarked rule must still copy")
	}

	var marked []string
	for _, s := range res.Skipped {
		if s.Reason == SkipMarked {
			marked = append(marked, s.Path)
		}
	}
	if len(marked) != 2 {
		t.Errorf("Skipped(marked) = %v, want [.scratch dist]", marked)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", res.Warnings)
	}
}

// A marker that is not in the comment block immediately above the pattern
// does nothing: a blank line or a pattern line breaks the association, and
// a marker on the pattern line itself is impossible (git would read it as
// part of the pattern). This pins the "directly above" rule so a stray
// marker elsewhere in the file cannot silently suppress copies.
func TestCopyIgnored_MarkerMustBeDirectlyAbovePattern(t *testing.T) {
	gitignore := strings.Join([]string{
		IgnoredCopyMarker,
		"",
		".env",
		IgnoredCopyMarker,
		"other",
		".tool/",
	}, "\n")
	fs, src, dst, g := markerFixture(t, gitignore, map[string]string{
		".env":       "SECRET=1\n",
		".tool/cfg":  "c",
		"other/file": "o",
	}, ".env", ".tool", "other")

	if _, err := CopyIgnored(fs, g, src, dst, IgnoredCopyOptions{}); err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}

	for _, rel := range []string{".env", ".tool/cfg"} {
		if exists, _ := afero.Exists(fs, filepath.Join(dst, rel)); !exists {
			t.Errorf("%s not copied; marker separated by a blank/pattern line must not apply", rel)
		}
	}
	if exists, _ := afero.Exists(fs, filepath.Join(dst, "other", "file")); exists {
		t.Error("other/ copied although its rule is directly below a marker")
	}
}

// Ignore rules can come from files other than the root .gitignore: nested
// .gitignore files (relative source path) and the per-repo exclude or the
// user's global excludes file (absolute source path). The marker is read
// from whichever file git names.
func TestCopyIgnored_MarkerHonouredInNestedAndAbsoluteSources(t *testing.T) {
	fs, src, dst := newCopyFixture(t, map[string]string{
		"sub/.gitignore":  IgnoredCopyMarker + "\nscratch/\n",
		"sub/scratch/a":   "a",
		".editor/session": "s",
	})
	global := "/home/u/.config/git/ignore"
	if err := afero.WriteFile(fs, global, []byte("# editor state\n"+IgnoredCopyMarker+"\n.editor/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g := &fakeIgnoredGit{out: "!! sub/scratch/\n!! .editor/\n", ignoreFiles: []string{global}}

	res, err := CopyIgnored(fs, g, src, dst, IgnoredCopyOptions{})
	if err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}
	if len(res.Copied) != 0 {
		t.Errorf("Copied = %v, want none", res.Copied)
	}
	if len(res.Skipped) != 2 {
		t.Errorf("Skipped = %v, want 2 marked skips", res.Skipped)
	}
}

// Paths no rule matches — a collapsed directory and what is in it — are
// copied as before.
func TestCopyIgnored_UnattributedEntryStillCopied(t *testing.T) {
	fs, src, dst := newCopyFixture(t, map[string]string{"cache/a.log": "l"})
	g := &fakeIgnoredGit{out: "!! cache/\n"}

	if _, err := CopyIgnored(fs, g, src, dst, IgnoredCopyOptions{}); err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}
	if exists, _ := afero.Exists(fs, filepath.Join(dst, "cache", "a.log")); !exists {
		t.Error("unattributed entry was not copied")
	}
}
