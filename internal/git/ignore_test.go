package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func ignoreRepo(t *testing.T) string {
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
	return dir
}

// matched asks MatchRules which of paths are ignored.
func matched(dir string, layers [][]RuleFile, paths []RulePath) ([]bool, error) {
	matches, err := New().MatchRules(context.Background(), dir, layers, paths)
	if err != nil {
		return nil, err
	}
	ignored := make([]bool, len(matches))
	for i, m := range matches {
		ignored[i] = m.Ignored
	}
	return ignored, nil
}

func rulePaths(names ...string) []RulePath {
	var paths []RulePath
	for _, n := range names {
		name, isDir := strings.CutSuffix(n, "/")
		paths = append(paths, RulePath{Path: name, IsDir: isDir})
	}
	return paths
}

// The rules given are matched by themselves: neither the worktree's ignore
// files, the user's, nor a repository named in the environment plays a part.
func TestMatchRules(t *testing.T) {
	dir := ignoreRepo(t)
	for _, f := range []string{
		filepath.Join(dir, ".gitignore"),
		filepath.Join(dir, ".git", "info", "exclude"),
		filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git", "ignore"),
	} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("elsewhere\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_DIR", filepath.Join(dir, ".git"))
	t.Setenv("GIT_WORK_TREE", dir)

	layers := [][]RuleFile{
		{{Content: "*.log\n!keep.log\nfold/\n"}, {Dir: "sub", Content: "/top\n"}},
		{{Content: "other\n"}},
	}
	paths := rulePaths("elsewhere", "a.log", "keep.log", "fold/", "x/fold", "d/fold/", "d/fold/in",
		"top", "sub/top", "sub/x/top", "other", ":(x)", "new\nline.log")
	got, err := matched(dir, layers, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{false, true, false, true, false, true, true, false, true, false, true, false, true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Nothing of the user's configuration reaches the matching but the settings
// that change how a pattern matches.
func TestMatchRules_IgnoresOtherConfiguration(t *testing.T) {
	dir := ignoreRepo(t)
	theirs := filepath.Join(t.TempDir(), "theirs")
	if err := os.WriteFile(theirs, []byte("elsewhere\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	config := "[core]\n\texcludesFile = " + filepath.ToSlash(theirs) + "\n\tignoreCase = true\n"
	global := filepath.Join(os.Getenv("HOME"), ".gitconfig")
	if err := os.WriteFile(global, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	if _, err := New().RunInDir(dir, "git", "config", "--unset", "core.ignoreCase"); err != nil {
		t.Log(err) // unset already
	}
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.excludesFile="+filepath.ToSlash(theirs)+"'")

	got, err := matched(dir, [][]RuleFile{{{Content: "UPPER\n"}}}, rulePaths("elsewhere", "upper"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []bool{false, true}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The throwaway repository is private, holds the rules and empty folders
// only, and is gone when the call returns, however it returns.
func TestMatchRules_Scratch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script for git")
	}
	dir := ignoreRepo(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, temp := t.TempDir(), t.TempDir()
	seen := filepath.Join(bin, "seen")
	shim := "#!/bin/sh\ncase \"$*\" in *check-ignore*)\n" +
		"ls -ld .. | cut -c1-10 >" + seen + "\n" +
		"find . -path ./.git -prune -o -type d -print -o -type f -print | sort >>" + seen + "\n" +
		"cat .gitignore >>" + seen + ";;\nesac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", temp)
	empty := func() {
		t.Helper()
		if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
			t.Errorf("temporary folder holds %v, %v", left, err)
		}
	}

	layers := [][]RuleFile{{{Content: "secret"}}}
	if _, err := matched(dir, layers, rulePaths("d/", "d/secret")); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := "drwx------\n.\n./.gitignore\n./d\nsecret\n"; string(got) != want {
		t.Errorf("git saw %q, want %q", got, want)
	}
	empty()

	if _, err := matched(dir, layers, rulePaths("../outside")); err == nil {
		t.Error("want an error")
	}
	empty()
}

func TestMatchRules_RefusesTemporaryFolderInWorktreeOrHub(t *testing.T) {
	dir := ignoreRepo(t)
	hub := t.TempDir()
	if err := os.WriteFile(filepath.Join(hub, "hop.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, temp := range []string{filepath.Join(dir, "tmp"), filepath.Join(hub, "tmp")} {
		if err := os.MkdirAll(temp, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", temp)
		_, err := matched(dir, [][]RuleFile{{{Content: "a"}}}, rulePaths("a"))
		if err == nil || !strings.Contains(err.Error(), "set TMPDIR") {
			t.Errorf("%s: err = %v, want a refusal", temp, err)
		}
		if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
			t.Errorf("%s holds %v, %v", temp, left, err)
		}
	}
}

func TestMatchRules_FailureIsShort(t *testing.T) {
	paths := rulePaths("../outside")
	for i := 0; i < 1000; i++ {
		paths = append(paths, RulePath{Path: "some-path"})
	}
	_, err := matched(ignoreRepo(t), [][]RuleFile{{{Content: "x\n"}}}, paths)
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

func TestMatchRules_Timeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script for git")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	ctx, cancel := context.WithTimeoutCause(context.Background(), 200*time.Millisecond, errors.New("gave up after 200ms"))
	defer cancel()
	_, err := New().MatchRules(ctx, t.TempDir(), [][]RuleFile{{{Content: "a\n"}}}, rulePaths("a"))
	if err == nil || !strings.Contains(err.Error(), "gave up after 200ms") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("call was not cut off: %s", time.Since(start))
	}
}

func TestIgnoreFiles(t *testing.T) {
	dir := ignoreRepo(t)
	config := os.Getenv("XDG_CONFIG_HOME")
	want := []string{filepath.Join(dir, ".git", "info", "exclude"), filepath.Join(config, "git", "ignore")}
	got, err := New().IgnoreFiles(context.Background(), dir)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("unset: got %q, %v, want %q", got, err, want)
	}

	if _, err := New().RunInDir(dir, "git", "config", "core.excludesFile", "~/mine"); err != nil {
		t.Fatal(err)
	}
	want[1] = filepath.Join(os.Getenv("HOME"), "mine")
	got, err = New().IgnoreFiles(context.Background(), dir)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("set: got %q, %v, want %q", got, err, want)
	}
}

// A match says which file and line it came from, the lines of files joined
// for one folder counted apart.
func TestMatchRules_NamesTheRule(t *testing.T) {
	layers := [][]RuleFile{{
		{Content: "\none", Name: ".gitignore"},
		{Content: "\n\ntwo", Name: "elsewhere/exclude"},
		{Dir: "sub", Content: "three", Name: "sub/.gitignore"},
	}}
	got, err := New().MatchRules(context.Background(), ignoreRepo(t), layers, rulePaths("one", "two", "sub/three", "four"))
	if err != nil {
		t.Fatal(err)
	}
	var rules []string
	for _, m := range got {
		rules = append(rules, m.Rule)
	}
	if want := []string{".gitignore:2", "elsewhere/exclude:3", "sub/.gitignore:1", ""}; !reflect.DeepEqual(rules, want) {
		t.Errorf("rules = %q, want %q", rules, want)
	}
}

// The two ways to write "é": as one rune, and as "e" and a combining accent.
var (
	composed   = "cl" + string([]byte{0xc3, 0xa9}) + ".pem"
	decomposed = "cle" + string([]byte{0xcc, 0x81}) + ".pem"
)

func TestMatchRules_ExceptionsAndSpellings(t *testing.T) {
	both := RulePath{Path: decomposed, Also: []string{composed}}
	for _, c := range []struct {
		name, negation string
		path           RulePath
		ignored        bool
	}{
		{"no exception", "!other", both, true},
		{"written composed", "!" + composed, both, false},
		{"written decomposed", "!" + decomposed, both, false},
		{"ascii, hits the composed name", "!cl*", both, false},
		// "e" is only there once the name is taken apart.
		{"ascii, hits the decomposed form only", "!cle*", both, true},
		{"ascii, decomposed is the only name", "!cle*", RulePath{Path: decomposed}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := matched(ignoreRepo(t), [][]RuleFile{{{Content: "*.pem\n" + c.negation}}}, []RulePath{c.path})
			if err != nil {
				t.Fatal(err)
			}
			if got[0] != c.ignored {
				t.Errorf("ignored = %v, want %v", got[0], c.ignored)
			}
		})
	}
}

// A rule file or folder already there under another spelling would be lost.
// Planted by hand, so that one disk that keeps names apart can tell.
func TestScratchRepo_NameTaken(t *testing.T) {
	fresh := func() *scratchRepo { return &scratchRepo{dir: t.TempDir(), folders: map[string]bool{}} }
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "another name") {
			t.Errorf("%s: err = %v, want a refusal", what, err)
		}
	}

	s := fresh()
	if err := os.Mkdir(filepath.Join(s.dir, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	refused("folder", s.mkdir("d/e"))

	s = fresh()
	if err := os.WriteFile(filepath.Join(s.dir, ".gitignore"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.writeRules(context.Background(), []RuleFile{{Content: "y"}}, nil, nil)
	refused("rule file", err)

	s = fresh()
	if err := os.Mkdir(filepath.Join(s.dir, "f"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.layOut(context.Background(), rulePaths("f"), make([]RuleMatch, 1))
	refused("file where a folder is", err)

	// One name written two ways is one folder.
	s = fresh()
	if err := errors.Join(s.mkdir(composed), s.mkdir(decomposed)); err != nil {
		t.Error(err)
	}
}

// The same from the outside, where the temporary folder ignores case.
func TestMatchRules_NameTakenOnThisDisk(t *testing.T) {
	probe := t.TempDir()
	if err := os.Mkdir(filepath.Join(probe, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(probe, "A")); err != nil {
		t.Skip("the disk keeps the two names apart")
	}
	layers := [][]RuleFile{{{Dir: "A", Content: "secret"}, {Dir: "a", Content: "other"}}}
	_, err := matched(ignoreRepo(t), layers, rulePaths("A/secret", "a/other"))
	if err == nil || !strings.Contains(err.Error(), "another name") {
		t.Errorf("err = %v, want a refusal", err)
	}
}

// What cannot be laid out is left unchecked, and costs no other path.
func TestMatchRules_TooLong(t *testing.T) {
	long := strings.Repeat("n", 300)
	for name, layer := range map[string][]RuleFile{
		"folder":    {{Content: "secret"}},
		"rule file": {{Content: "secret"}, {Dir: long, Content: "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := RulePath{Path: long, IsDir: true}
			if name == "rule file" {
				path = RulePath{Path: long + "/f"}
			}
			got, err := New().MatchRules(context.Background(), ignoreRepo(t), [][]RuleFile{layer},
				[]RulePath{path, {Path: "secret"}, {Path: "plain"}})
			if err != nil {
				t.Fatal(err)
			}
			if got[0].Unchecked == nil || got[1].Unchecked != nil || !got[1].Ignored || got[2].Unchecked != nil || got[2].Ignored {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// A relative TMPDIR is under the current directory, here a worktree.
func TestMatchRules_RefusesRelativeTemporaryFolderInWorktree(t *testing.T) {
	dir := ignoreRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("TMPDIR", "tmp")
	_, err := matched(dir, [][]RuleFile{{{Content: "a"}}}, rulePaths("a"))
	if err == nil || !strings.Contains(err.Error(), "set TMPDIR") {
		t.Errorf("err = %v, want a refusal", err)
	}
}

// The loops between the git calls end with the context, and say why.
func TestScratchRepo_Cancelled(t *testing.T) {
	why := errors.New("why")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(why)
	s := &scratchRepo{dir: t.TempDir(), folders: map[string]bool{}}
	paths := []RulePath{{Path: "d", IsDir: true}}
	if _, _, err := s.layOut(ctx, paths, make([]RuleMatch, 1)); !errors.Is(err, why) {
		t.Errorf("layOut: err = %v", err)
	}
	if _, err := s.writeRules(ctx, []RuleFile{{Content: "y"}}, paths, make([]RuleMatch, 1)); !errors.Is(err, why) {
		t.Errorf("writeRules: err = %v", err)
	}
	if left, err := os.ReadDir(s.dir); err != nil || len(left) != 0 {
		t.Errorf("made %v, %v", left, err)
	}
}
