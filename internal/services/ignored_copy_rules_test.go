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
			// Guard: held before the fix.
			name:   "marked outer folder rule",
			files:  map[string]string{".gitignore": m + "\nc/\n", "c/.gitignore": "*\n", "c/f": "x"},
			marked: []string{"c"},
		},
		{
			// Guard: held before the fix.
			name: "marked folder below an unmarked one",
			files: map[string]string{
				".gitignore": "c/\n" + m + "\n", "c/.gitignore": "*\n", "c/f": "x",
			},
			copied: []string{"c/", "c/.gitignore", "c/f"},
		},
		{
			// Guard: held before the fix. git reads nothing in a folder a rule ignores: that rule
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
			// Guard: held before the fix.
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
	if got := tree(t, dst); got != nil {
		t.Errorf("dry run wrote %q", got)
	}
	run := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got, want := lines(dry, SkipMarked), []string{"c(1)", "d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("dry run marked skips = %q, want %q", got, want)
	}
	if !reflect.DeepEqual(dry, run) {
		t.Errorf("dry run %+v, run %+v", dry, run)
	}
}

// The two ways to write "é": as one rune, and as "e" and a combining accent.
var (
	composed   = "cl" + string([]byte{0xc3, 0xa9}) + ".pem"
	decomposed = "cle" + string([]byte{0xcc, 0x81}) + ".pem"
)

// Where git composes names, a pattern written one way matches a file named the
// other way, whichever is which.
func TestCopyIgnored_EitherUnicodeForm(t *testing.T) {
	for _, c := range []struct {
		name, onDisk, inRule string
		composes, marked     bool
	}{
		{"decomposed name", decomposed, composed, true, true},
		{"decomposed pattern", composed, decomposed, true, true},
		// Guard: names stay bytes where git leaves them so.
		{"git does not compose", decomposed, composed, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs, src, dst := newCopyFixture(t, map[string]string{
				".gitignore": m + "\nx\n", "c/" + c.onDisk: "SECRET", "c/keep": "k",
			})
			g := &fakeIgnoredGit{
				out: "!! c/\n", composes: c.composes,
				rules: map[string]fakeIgnoreRule{"c/" + c.inRule: {source: ".gitignore", line: 2, pattern: "x"}},
			}
			if _, err := CopyIgnored(fs, g, src, dst, IgnoredCopyOptions{}); err != nil {
				t.Fatal(err)
			}
			if has(t, fs, filepath.Join(dst, "c", c.onDisk)) == c.marked {
				t.Errorf("copied = %v, want %v", c.marked, !c.marked)
			}
			if !has(t, fs, filepath.Join(dst, "c", "keep")) {
				t.Error("c/keep not copied")
			}
		})
	}
}

// The same against git itself, which composes names on macOS only.
func TestCopyIgnored_EitherUnicodeFormWithGit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("git composes names on macOS only")
	}
	for _, c := range []struct {
		name  string
		files map[string]string
	}{
		{"decomposed name", map[string]string{
			".gitignore": "*.log\n\n" + m + "\n" + composed + "\n", "c/" + decomposed: "SECRET", "c/x.log": "l",
		}},
		{"decomposed pattern", map[string]string{
			".gitignore": "*.log\nc/*\n\n" + m + "\n" + decomposed + "\n", "c/" + composed: "SECRET", "c/x.log": "l",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, dst := ignoredRepo(t, c.files)
			res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
			if got, want := tree(t, dst), []string{"c/", "c/x.log"}; !reflect.DeepEqual(got, want) {
				t.Errorf("copied %q, want %q (warnings %v)", got, want, res.Warnings)
			}
		})
	}
}

// git skips a byte order mark at the start of an ignore file.
func TestCopyIgnored_MarkerAfterByteOrderMark(t *testing.T) {
	const bom = "\ufeff"
	src, dst := ignoredRepo(t, map[string]string{
		".gitignore":   bom + m + "\nroot\n",
		"c/.gitignore": bom + m + "\n*\n",
		"c/f":          "x",
		"root":         "x",
		"excluded":     "x",
		"global":       "x",
	})
	writeFiles(t, src, map[string]string{
		".git/info/exclude":    bom + m + "\nexcluded\n",
		"../config/git/ignore": bom + m + "\nglobal\n",
	})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got, want := lines(res, SkipMarked), []string{"c", "excluded", "global", "root"}; !reflect.DeepEqual(got, want) {
		t.Errorf("marked skips = %q, want %q (copied %q)", got, want, tree(t, dst))
	}
}

// On a disk that ignores case git reads a .gitignore however it is spelled.
func TestCopyIgnored_GitignoreSpelledInAnotherCase(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{"c/.GitIgnore": m + "\n*\n", "c/f": "x"})
	if _, err := os.Stat(filepath.Join(src, "c", ".gitignore")); err != nil {
		t.Skip("case-sensitive disk: git does not read it")
	}
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got := tree(t, dst); got != nil {
		t.Errorf("copied %q, want nothing (warnings %v)", got, res.Warnings)
	}
}

// Leaving a marked file out costs its folder nothing else: the empty folders
// beside it are still created.
func TestCopyIgnored_MarkedFileKeepsEmptyFolders(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\n.env\n", "c/.env": "S", "c/d/.env": "S"})
	if err := os.MkdirAll(filepath.Join(src, "c", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got, want := tree(t, dst), []string{"c/", "c/empty/"}; !reflect.DeepEqual(got, want) {
		t.Errorf("copied %q, want %q", got, want)
	}
	if got, want := lines(res, SkipMarked), []string{"c(1)", "c/d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("marked skips = %q, want %q", got, want)
	}
}

// A folder that cannot be listed is still reported when the file beside it is
// marked.
func TestCopyIgnored_MarkedFileKeepsUnreadableFolderWarning(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder its owner cannot read")
	}
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\n.env\n\n*.x\n", "c/.env": "S", "c/locked/a.x": "a"})
	locked := filepath.Join(src, "c", "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(locked, 0o755)
		_ = os.Chmod(filepath.Join(dst, "c", "locked"), 0o755)
	})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not copy c:") {
		t.Errorf("warnings = %v, want one for c", res.Warnings)
	}
}

// Nothing left unchecked, nothing to warn about.
func TestCopyIgnored_NoWarningWhenNothingIsLeftUnchecked(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\nzz\n\nbig\n", "big": "0123456789"})
	res := copyIgnored(t, brokenIgnore{git.New()}, src, dst, IgnoredCopyOptions{MaxBytes: 5})
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %q", res.Warnings)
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
		strings.Join(want[:markerWarningNames], ", ") + " and 6 more. Copy what you need from " + src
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
		// Guard.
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

// Guard: the marker is the reason given for an entry that is also too large.
func TestCopyIgnored_MarkedOutranksSize(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\nbig\n", "big": "0123456789"})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{MaxBytes: 5})
	if got, want := lines(res, SkipMarked), []string{"big"}; !reflect.DeepEqual(got, want) || len(res.Skipped) != 1 {
		t.Errorf("skipped = %+v, want one marked skip", res.Skipped)
	}
}
