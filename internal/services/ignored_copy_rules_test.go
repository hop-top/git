package services

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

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
			// The catch-all below does not take the key out of the marker.
			name: "own marked pattern before a catch-all",
			files: map[string]string{
				"c/.gitignore": m + "\n*.key\n\n*\n",
				"c/a.key":      "SECRET",
			},
			copied: []string{"c/", "c/.gitignore"},
			marked: []string{"c(1)"},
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
			name: "marked pattern inside an ignored folder",
			files: map[string]string{
				".gitignore":    "config/\n" + m + "\n.env\n",
				"config/.env":   "SECRET",
				"config/d/.env": "SECRET",
				"config/keep":   "k",
			},
			copied: []string{"config/", "config/keep"},
			marked: []string{"config(1)", "config/d"},
		},
		{
			name: "marked folder pattern inside an ignored folder",
			files: map[string]string{
				".gitignore":         "config/\n" + m + "\nsecrets/\n",
				"config/secrets/key": "SECRET",
				"config/a/secrets":   "a file, not a folder",
			},
			copied: []string{"config/", "config/a/", "config/a/secrets"},
			marked: []string{"config/secrets"},
		},
		{
			name: "anchored and ** patterns in a nested file",
			files: map[string]string{
				".gitignore":         "sub/\n",
				"sub/.gitignore":     m + "\n/top\n" + m + "\ndeep/**/key\n",
				"sub/top":            "SECRET",
				"sub/x/top":          "t",
				"sub/deep/a/b/key":   "SECRET",
				"sub/deep/a/b/other": "o",
			},
			copied: []string{"sub/", "sub/.gitignore", "sub/deep/", "sub/deep/a/", "sub/deep/a/b/", "sub/deep/a/b/other", "sub/x/", "sub/x/top"},
			marked: []string{"sub(1)", "sub/deep/a/b(1)"},
		},
		{
			name: "nested repository inside an ignored folder",
			files: map[string]string{
				".gitignore":    "vendor/\n" + m + "\n.env\n",
				"vendor/r/.env": "SECRET",
				"vendor/r/a":    "a",
			},
			copied: []string{"vendor/", "vendor/r/", "vendor/r/a"},
			marked: []string{"vendor/r(1)"},
		},
		{
			name: "negation below in the same file",
			files: map[string]string{
				".gitignore":          "config/\n" + m + "\n.env*\n!.env.example\n",
				"config/.env":         "SECRET",
				"config/.env.example": "e",
			},
			copied: []string{"config/", "config/.env.example"},
			marked: []string{"config(1)"},
		},
		{
			// git reads nothing in an ignored folder, so what is in there
			// takes nothing back.
			name: "negation in another file",
			files: map[string]string{
				".gitignore":        "config/\n" + m + "\n.env\n",
				"config/.gitignore": "!.env\n",
				"config/.env":       "SECRET",
			},
			copied: []string{"config/", "config/.gitignore"},
			marked: []string{"config(1)"},
		},
		{
			name: "negation in a deeper file with markers of its own",
			files: map[string]string{
				".gitignore":        "config/\n" + m + "\n.env\n",
				"config/.gitignore": m + "\n*.key\n!.env\n",
				"config/.env":       "SECRET",
				"config/a.key":      "SECRET",
			},
			copied: []string{"config/", "config/.gitignore"},
			marked: []string{"config(2)"},
		},
		{
			name: "negation in info/exclude below its marked pattern",
			files: map[string]string{
				".gitignore":          "config/\n",
				".git/info/exclude":   m + "\n.env*\n!.env.example\n",
				"config/.env":         "SECRET",
				"config/.env.example": "e",
			},
			copied: []string{"config/", "config/.env.example"},
			marked: []string{"config(1)"},
		},
		{
			// Each file's marks stand on their own: the exception in one
			// takes nothing from the other.
			name: "one file's exception against another's mark",
			files: map[string]string{
				".gitignore":        "config/\n" + m + "\n*.pem\n!open.pem\n",
				".git/info/exclude": m + "\nopen.*\n",
				"config/open.pem":   "SECRET",
				"config/keep":       "k",
			},
			copied: []string{"config/", "config/keep"},
			marked: []string{"config(1)"},
		},
		{
			name: "negation above the marked pattern",
			files: map[string]string{
				".gitignore":  "config/\n!.env\n" + m + "\n.env\n",
				"config/.env": "SECRET",
			},
			marked: []string{"config"},
		},
		{
			name: "escaped and trailing-space patterns, byte order mark",
			files: map[string]string{
				".gitignore": "\ufeff" + m + "\n\\#a\n" + m + "\nb\\ \n" + m + "\nc   \n\nd/\n",
				"d/#a":       "SECRET",
				"d/b ":       "SECRET",
				"d/c":        "SECRET",
				"d/b":        "b",
			},
			copied: []string{"d/", "d/b"},
			marked: []string{"d(3)"},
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

// The user's core.ignoreCase decides how marked patterns match, as it does
// for the rest of git.
func TestCopyIgnored_MarkedPatternHonoursIgnoreCase(t *testing.T) {
	for value, marked := range map[string][]string{"true": {"d"}, "false": nil} {
		t.Run(value, func(t *testing.T) {
			src, dst := ignoredRepo(t, map[string]string{".gitignore": "d/\n" + m + "\nSECRET\n", "d/secret": "s"})
			if _, err := git.New().RunInDir(src, "git", "config", "core.ignoreCase", value); err != nil {
				t.Fatal(err)
			}
			res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
			if got := lines(res, SkipMarked); !reflect.DeepEqual(got, marked) {
				t.Errorf("marked skips = %q, want %q (warnings %v)", got, marked, res.Warnings)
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
				".gitignore": m + "\n" + c.inRule + "\n", "c/" + c.onDisk: "SECRET", "c/keep": "k",
			})
			g := &fakeIgnoredGit{
				out: "!! c/\n", composes: c.composes,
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

// brokenIgnore is real git whose rule matching fails.
type brokenIgnore struct{ *git.Git }

func (brokenIgnore) MatchRules(context.Context, string, [][]git.RuleFile, []git.RulePath) ([]git.RuleMatch, error) {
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

// unreadableSource names a folder where an ignore file should be.
type unreadableSource struct {
	*git.Git
	path string
}

func (u unreadableSource) IgnoreFiles(context.Context, string) ([]string, error) {
	return []string{u.path}, nil
}

// An ignore file that cannot be read might hold a marker.
func TestCopyIgnored_UnreadableIgnoreFileIsNotCopied(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": "a\nb\n", "a": "a", "b": "b"})
	res := copyIgnored(t, unreadableSource{git.New(), src}, src, dst, IgnoredCopyOptions{})
	if got := tree(t, dst); got != nil {
		t.Errorf("copied %q, want nothing", got)
	}
	if got, want := lines(res, SkipUnverified), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unverified = %q, want %q", got, want)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not read "+src) {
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

// Each skip names the marked patterns behind it, by the file and line they
// have there.
func TestCopyIgnored_SkipsNameTheRule(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{
		".gitignore":   "config/\n# a note\n" + m + "\n.env\nplain\nlocal\n",
		"config/.env":  "S",
		"config/keep":  "k",
		"both/.env":    "S",
		"both/key":     "S",
		"c/.gitignore": "\n\n" + m + "\n*\n",
		"c/f":          "x",
		"local":        "x",
	})
	writeFiles(t, src, map[string]string{".git/info/exclude": m + "\nkey\n"})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	got := map[string][]string{}
	for _, s := range res.Skipped {
		for _, r := range s.Rules {
			got[s.Path] = append(got[s.Path], strings.TrimPrefix(r, filepath.ToSlash(src)+"/"))
		}
	}
	for _, rules := range got {
		sort.Strings(rules)
	}
	want := map[string][]string{
		"config": {".gitignore:4"},
		"both":   {".git/info/exclude:2", ".gitignore:4"},
		"c":      {"c/.gitignore:4"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rules = %q, want %q", got, want)
	}
}

// git takes no ignore rules from a folder called .gitignore.
func TestCopyIgnored_FolderNamedGitignore(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{
		".gitignore":          "d/\nok\n\n" + m + "\n.env\n",
		"d/.gitignore/inside": "x",
		"d/f":                 "x",
		"ok":                  "x",
	})
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	want := []string{"d/", "d/.gitignore/", "d/.gitignore/inside", "d/f", "ok"}
	if got := tree(t, dst); !reflect.DeepEqual(got, want) || len(res.Warnings) != 0 {
		t.Errorf("copied %q, want %q (warnings %v)", got, want, res.Warnings)
	}
}

// An ignore file that cannot be read costs the folder it governs only,
// marker or none.
func TestCopyIgnored_UnreadableGitignoreCostsItsFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a symlink loop and a file its owner cannot read")
	}
	for name, spoil := range map[string]func(file string) error{
		"symlink loop": func(file string) error { return os.Symlink(".gitignore", file) },
		"unreadable": func(file string) error {
			return os.WriteFile(file, []byte("*\n"), 0)
		},
	} {
		for _, marker := range []string{"", m + "\n"} {
			t.Run(fmt.Sprintf("%s marker=%t", name, marker != ""), func(t *testing.T) {
				src, dst := ignoredRepo(t, map[string]string{
					".gitignore": "u/\nok/\n\n" + marker + ".env\n", "u/f": "x", "ok/f": "x",
				})
				if err := spoil(filepath.Join(src, "u", ".gitignore")); err != nil {
					t.Fatal(err)
				}
				res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
				if got, want := tree(t, dst), []string{"ok/", "ok/f"}; !reflect.DeepEqual(got, want) {
					t.Errorf("copied %q, want %q", got, want)
				}
				if got, want := lines(res, SkipUnverified), []string{"u"}; !reflect.DeepEqual(got, want) {
					t.Errorf("unverified = %q, want %q (warnings %v)", got, want, res.Warnings)
				}
			})
		}
	}
}

// A path the temporary folder has no room for costs only itself.
func TestCopyIgnored_PathTooLongForTemporaryFolder(t *testing.T) {
	limit := map[string]int{"darwin": 1024, "linux": 4096}[runtime.GOOS]
	if limit == 0 {
		t.Skip("path limit not known")
	}
	long := strings.Repeat("a", 200) + "/" + strings.Repeat("b", 200)
	src, dst := ignoredRepo(t, map[string]string{
		".gitignore": "u/\nok\n\n" + m + "\n.env\n", "u/keep": "k", "u/" + long + "/f": "x", "ok": "x",
	})
	temp := t.TempDir()
	for len(temp) < limit-450 {
		temp = filepath.Join(temp, strings.Repeat("t", 100))
	}
	if err := os.MkdirAll(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", temp)
	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if !has(t, afero.NewOsFs(), filepath.Join(dst, "u", "keep")) || !has(t, afero.NewOsFs(), filepath.Join(dst, "ok")) {
		t.Errorf("copied %.200q (warnings %.200v)", tree(t, dst), res.Warnings)
	}
	if has(t, afero.NewOsFs(), filepath.Join(dst, "u", long, "f")) {
		t.Error("the path that could not be checked was copied")
	}
	if got := lines(res, SkipUnverified); len(got) != 1 || !strings.HasPrefix(got[0], "u/aaa") {
		t.Errorf("unverified = %.200q", got)
	}
}

// An exception written for a name that is not plain ASCII applies however the
// disk stores it; an ASCII one that hits the decomposed form only does not.
func TestCopyIgnored_UnicodeExceptionWithGit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("git composes names on macOS only")
	}
	for name, c := range map[string]struct {
		negation string
		copied   []string
	}{
		"written for the name":   {"!" + composed, []string{"d/", "d/" + decomposed}},
		"written decomposed":     {"!" + decomposed, []string{"d/", "d/" + decomposed}},
		"ascii, decomposed only": {"!cle*", nil},
	} {
		t.Run(name, func(t *testing.T) {
			src, dst := ignoredRepo(t, map[string]string{
				".gitignore": "d/\n" + m + "\n*.pem\n" + c.negation + "\n", "d/" + decomposed: "s",
			})
			res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
			if got := tree(t, dst); !reflect.DeepEqual(got, c.copied) {
				t.Errorf("copied %q, want %q (warnings %v)", got, c.copied, res.Warnings)
			}
		})
	}
}

// gitShim puts a shell script first on PATH as git, running body and then
// the real git.
func gitShim(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script for git")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\n" + body + "\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The limit is on the whole check: calls that each fit in it do not add up
// past it.
func TestCopyIgnored_CheckHasOneTimeLimit(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\nzz\n\nok\n", "ok": "x"})
	gitShim(t, `case "$*" in *status*) ;; *) sleep 0.4 ;; esac`)
	defer func(d time.Duration) { markerCheckTimeout = d }(markerCheckTimeout)
	markerCheckTimeout = time.Second

	res := copyIgnored(t, git.New(), src, dst, IgnoredCopyOptions{})
	if got := lines(res, SkipUnverified); !reflect.DeepEqual(got, []string{"ok"}) {
		t.Errorf("unverified = %q (warnings %v)", got, res.Warnings)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "gave up after 1s") {
		t.Errorf("warnings = %q", res.Warnings)
	}
}

// A signal during the check ends it: nothing is copied, nothing is left in
// the temporary folder.
func TestCopyIgnored_InterruptedCheck(t *testing.T) {
	src, dst := ignoredRepo(t, map[string]string{".gitignore": m + "\nzz\n\nok\n", "ok": "x"})
	gitShim(t, `case "$*" in *check-ignore*) kill -TERM $PPID; sleep 20 ;; esac`)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)

	start := time.Now()
	_, err := CopyIgnored(afero.NewOsFs(), git.New(), src, dst, IgnoredCopyOptions{})
	var interrupted *Interrupted
	if !errors.As(err, &interrupted) || interrupted.Signal != syscall.SIGTERM {
		t.Errorf("err = %v, want interrupted by SIGTERM", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("the check was not cut off: %s", time.Since(start))
	}
	if got := tree(t, dst); got != nil {
		t.Errorf("copied %q", got)
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("temporary folder holds %v, %v", left, err)
	}
}

// Reading the ignore files ends with the context too.
func TestMarkerSources_Cancelled(t *testing.T) {
	src, _ := ignoredRepo(t, map[string]string{".gitignore": m + "\nzz\n", "zz": "x"})
	why := errors.New("why")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(why)
	sources, unread := markerSources(ctx, afero.NewOsFs(), git.New(), src, []string{"zz"}, &treeScan{})
	if len(sources) != 0 || len(unread) != 1 || !errors.Is(unread[0].err, why) {
		t.Errorf("sources = %v, unread = %v", sources, unread)
	}
}
