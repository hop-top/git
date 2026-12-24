package services

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"hop.top/git/internal/git"
)

const m = IgnoredCopyMarker

// ignoredRepo builds a repository holding files and returns it with an empty
// destination, using only the configuration under its own temporary home.
func ignoredRepo(t *testing.T, files map[string]string) (src, dst string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	src, dst = filepath.Join(root, "src"), filepath.Join(root, "dst")
	for _, d := range []string{src, dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := git.New().RunInDir(src, "git", "init", "-q"); err != nil {
		t.Fatalf("git init: %v", err)
	}
	writeFiles(t, src, files)
	return src, dst
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func copyIgnored(t *testing.T, g StatusRunner, src, dst string, opts IgnoredCopyOptions) *IgnoredCopyResult {
	t.Helper()
	res, err := CopyIgnored(afero.NewOsFs(), g, src, dst, opts)
	if err != nil {
		t.Fatalf("CopyIgnored: %v", err)
	}
	return res
}

// tree lists everything under dir, folders with a trailing slash.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if d.IsDir() {
			rel += "/"
		}
		got = append(got, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	return got
}

// lines renders the skips for one reason as "path" or "path(n)".
func lines(res *IgnoredCopyResult, reason SkipReason) []string {
	var got []string
	for _, s := range res.Skipped {
		if s.Reason != reason {
			continue
		}
		if s.Files > 0 {
			got = append(got, fmt.Sprintf("%s(%d)", s.Path, s.Files))
		} else {
			got = append(got, s.Path)
		}
	}
	sort.Strings(got)
	return got
}

// Whatever way git reports it, what a marked rule ignores is not copied, and
// is reported: one line per folder.
func TestCopyIgnored_MarkedIsNeverCopied(t *testing.T) {
	cases := []struct {
		name   string
		files  map[string]string
		copied []string // the whole destination
		marked []string
	}{
		{
			name:   "own star",
			files:  map[string]string{"c/.gitignore": m + "\n*\n", "c/f": "x", "c/sub/g": "x"},
			marked: []string{"c"},
		},
		{
			name:   "own star with folders negated",
			files:  map[string]string{"c/.gitignore": m + "\n*\n!*/\n", "c/f": "x", "c/sub/g": "x"},
			marked: []string{"c"},
		},
		{
			name:   "folder collapsed into its parent",
			files:  map[string]string{"tools/cache/.gitignore": m + "\n*\n", "tools/cache/f": "x"},
			marked: []string{"tools"},
		},
		{
			name:   "marked file in a folder holding nothing else",
			files:  map[string]string{".gitignore": m + "\n.env\n", "config/.env": "SECRET"},
			marked: []string{"config"},
		},
		{
			name: "marked file beside unmarked ones",
			files: map[string]string{
				".gitignore":     m + "\n.env\n*.local\n",
				"config/.env":    "SECRET",
				"config/a.local": "a",
			},
			copied: []string{"config/", "config/a.local"},
			marked: []string{"config(1)"},
		},
		{
			name: "marked files at several depths",
			files: map[string]string{
				".gitignore":     "*.yml\nk\n\n" + m + "\n.env\n",
				"config/.env":    "SECRET",
				"config/app.yml": "a",
				"config/d/.env":  "SECRET",
				"config/d/k":     "k",
				"config/e/.env":  "SECRET",
			},
			copied: []string{"config/", "config/app.yml", "config/d/", "config/d/k"},
			marked: []string{"config(1)", "config/d(1)", "config/e"},
		},
		{
			name: "own pattern over part of a folder",
			files: map[string]string{
				"c/.gitignore": m + "\n*.key\n\n*\n",
				"c/a.key":      "SECRET",
			},
			marked: nil,
			copied: []string{"c/", "c/.gitignore", "c/a.key"},
		},
		{
			name: "own marked pattern after a catch-all",
			files: map[string]string{
				"c/.gitignore": "*\n\n" + m + "\n*.key\n",
				"c/a.key":      "SECRET",
				"c/b":          "b",
			},
			copied: []string{"c/", "c/.gitignore", "c/b"},
			marked: []string{"c(1)"},
		},
		{
			name:   "own ?*",
			files:  map[string]string{"c/.gitignore": m + "\n?*\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			name:   "own [!/]*",
			files:  map[string]string{"c/.gitignore": m + "\n[!/]*\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			name: "own .gitignore path holding :<digits>:",
			files: map[string]string{
				"a:1:b/.gitignore": m + "\n*\n",
				"a:1:b/f":          "x",
			},
			marked: []string{"a:1:b"},
		},
		{
			name:   "outer contents pattern",
			files:  map[string]string{".gitignore": m + "\nc/**\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			name:   "negated outer rule",
			files:  map[string]string{".gitignore": "!c/\n", "c/.gitignore": m + "\n*\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			name:   "marked outer folder rule",
			files:  map[string]string{".gitignore": m + "\nc/\n", "c/.gitignore": "*\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			name: "marked folder below an unmarked one",
			files: map[string]string{
				".gitignore": "c/\n" + m + "\n", "c/.gitignore": "*\n", "c/f": "x",
			},
			copied: []string{"c/", "c/.gitignore", "c/f"},
		},
		{
			// git reads nothing in a folder a rule ignores: that rule
			// decides everything in it.
			name: "unmarked folder rule decides what is inside",
			files: map[string]string{
				".gitignore":   "c/\n" + m + "\n.env\n",
				"c/.env":       "x",
				"c/.gitignore": m + "\n*\n",
			},
			copied: []string{"c/", "c/.env", "c/.gitignore"},
		},
		{
			// A negation ignores nothing, whatever is written above it.
			name:   "marker above a negation",
			files:  map[string]string{"c/.gitignore": "*\n" + m + "\n!*/\n", "c/sub/f": "x"},
			copied: []string{"c/", "c/.gitignore", "c/sub/", "c/sub/f"},
		},
		{
			name: "marker in the parent's .gitignore",
			files: map[string]string{
				".gitignore":     "kept\n",
				"sub/kept":       "x",
				"sub/.gitignore": m + "\nscratch\n",
				"sub/scratch":    "s",
			},
			copied: []string{"sub/", "sub/kept"},
			marked: []string{"sub/scratch"},
		},
		{
			name: "names git would quote or read as magic",
			files: map[string]string{
				".gitignore": m + "\nsecret*\n\n:*\n",
				"secret é":   "x",
				":(x)":       "c",
				"d/secret é": "x",
			},
			copied: []string{":(x)"},
			marked: []string{"d", "secret é"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(c.name, ":") {
				t.Skip("':' in file names")
			}
			src, dst := ignoredRepo(t, c.files)
			res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
			if len(res.Warnings) != 0 {
				t.Errorf("warnings: %v", res.Warnings)
			}
			if got := tree(t, dst); !reflect.DeepEqual(got, c.copied) {
				t.Errorf("copied %q, want %q", got, c.copied)
			}
			if got := lines(res, SkipMarked); !reflect.DeepEqual(got, c.marked) {
				t.Errorf("marked skips = %q, want %q", got, c.marked)
			}
		})
	}
}

// A marker in info/exclude or in the excludes file is found too, the latter
// behind a path git would quote.
func TestCopyIgnored_MarkerOutsideTheWorktree(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{"a/one": "1", "b/two": "2", "c": "3"})
	writeFiles(t, src, map[string]string{".git/info/exclude": m + "\none\n\nc\n"})
	global := filepath.Join(filepath.Dir(src), "règles é")
	writeFiles(t, filepath.Dir(src), map[string]string{"règles é": m + "\ntwo\n"})
	if _, err := git.New().RunInDir(src, "git", "config", "core.excludesFile", global); err != nil {
		t.Fatal(err)
	}
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got, want := lines(res, SkipMarked), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("marked skips = %q, want %q (warnings %v)", got, want, res.Warnings)
	}
	if got, want := tree(t, dst), []string{"c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied %q, want %q", got, want)
	}
}

// What the preview says is what the run does.
func TestCopyIgnored_DryRunReportsTheSameSkips(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{
		".gitignore": m + "\n.env\n\n*.local\n", "c/.env": "S", "c/a.local": "a", "d/.env": "S",
	})
	dry := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{DryRun: true})
	run := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if !reflect.DeepEqual(dry, run) {
		t.Errorf("dry run %+v, run %+v", dry, run)
	}
}

// Names git status quotes without -z are copied like any other.
func TestCopyIgnored_NamesGitWouldQuote(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("'\"' and newlines in file names")
	}
	names := []string{"a b.env", "é.env", "q\"uote.env", "new\nline.env", "trailing .env "}
	files := map[string]string{".gitignore": "*.env\n*.env\\ \n"}
	for _, n := range names {
		files[n] = "x"
	}
	src, dst := ignoredRepo(t, files)
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	sort.Strings(names)
	if got := tree(t, dst); !reflect.DeepEqual(got, names) {
		t.Errorf("copied %q, want %q (warnings %v)", got, names, res.Warnings)
	}
}

// brokenIgnore is real git whose rule lookup fails.
type brokenIgnore struct{ *git.Git }

func (brokenIgnore) CheckIgnore(string, []string) ([]git.IgnoreMatch, error) {
	return nil, errors.New("git check-ignore: exit status 128: fatal: boom")
}

// When git cannot answer and a marker is in play, nothing it was asked about
// is copied; each is named, in one warning.
func TestCopyIgnored_UnansweredIsNotCopied(t *testing.T) {
	files := map[string]string{".gitignore": m + "\nzz\n\n*.e\n", "d/x.e": "x"}
	var want []string
	for i := 0; i < markerWarningNames+5; i++ {
		name := fmt.Sprintf("f%02d.e", i)
		files[name], want = "x", append(want, name)
	}
	want = append([]string{"d"}, want...)
	src, dst := ignoredRepo(t, files)

	res := copyIgnored(t, brokenIgnore{git.New()}, src, dst, IgnoredCopyOptions{})
	if got := tree(t, dst); got != nil {
		t.Errorf("copied %q, want nothing", got)
	}
	if got := lines(res, SkipUnverified); !reflect.DeepEqual(got, want) {
		t.Errorf("unverified = %q, want %q", got, want)
	}
	warning := "could not check ignore rules for #-hop-# markers (git check-ignore: exit status 128: fatal: boom); not copied: " +
		strings.Join(want[:markerWarningNames], ", ") + " and 6 more"
	if !reflect.DeepEqual(res.Warnings, []string{warning}) {
		t.Errorf("warnings = %q, want %q", res.Warnings, warning)
	}
}

// With no marker anywhere there is nothing to honour: git is not asked, so it
// cannot stop the copy. A marker anywhere that applies gets it asked.
func TestCopyIgnored_AsksOnlyWhenAMarkerExists(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		asked bool
	}{
		{"none", map[string]string{".gitignore": "c\n", "c/.gitignore": "# plain\n*\n", "c/f": "x"}, false},
		{"root", map[string]string{".gitignore": m + "\nzz\n\nc\n", "c": "x"}, true},
		{"inside the folder", map[string]string{"c/d/.gitignore": m + "\n*\n", "c/d/f": "x"}, true},
		{"info/exclude", map[string]string{".git/info/exclude": m + "\nzz\n\nc\n", "c": "x"}, true},
		{"excludes file", map[string]string{"../config/git/ignore": m + "\nzz\n\nc\n", "c": "x"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, dst := ignoredRepo(t, c.files)
			res := copyIgnored(t, brokenIgnore{git.New()}, src, dst, IgnoredCopyOptions{})
			asked := len(lines(res, SkipUnverified)) > 0
			if asked != c.asked {
				t.Errorf("asked = %v, want %v (copied %q, warnings %v)", asked, c.asked, res.Copied, res.Warnings)
			}
			if !c.asked && (len(res.Copied) != 1 || len(res.Warnings) != 0) {
				t.Errorf("copied %q, warnings %v", res.Copied, res.Warnings)
			}
		})
	}
}

// A rule whose file cannot be read cannot be checked either.
func TestCopyIgnored_UnreadableRuleSourceIsNotCopied(t *testing.T) {
	afs, src, dst := newCopyFixture(t, map[string]string{
		".gitignore": m + "\nzz\n", "a": "a", "b": "b",
	})
	g := &fakeIgnoredGit{
		out:   "!! a\n!! b\n",
		rules: map[string]fakeIgnoreRule{"a": {source: "gone", line: 1, pattern: "a"}},
	}
	res, err := CopyIgnored(afs, g, src, dst, IgnoredCopyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Copied, []string{"b"}) || !reflect.DeepEqual(lines(res, SkipUnverified), []string{"a"}) {
		t.Errorf("copied %q, unverified %q", res.Copied, lines(res, SkipUnverified))
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not read gone") {
		t.Errorf("warnings = %v", res.Warnings)
	}
}

// The marker is the reason given for an entry that is also too large.
func TestCopyIgnored_MarkedOutranksSize(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\nbig\n", "big": "0123456789"})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{MaxBytes: 5})
	if got, want := lines(res, SkipMarked), []string{"big"}; !reflect.DeepEqual(got, want) || len(res.Skipped) != 1 {
		t.Errorf("skipped = %+v, want one marked skip", res.Skipped)
	}
}
