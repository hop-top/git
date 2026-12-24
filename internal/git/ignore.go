package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// RuleFile is a .gitignore to match against.
type RuleFile struct {
	Dir     string // its folder, slash-separated; empty for the top
	Content string // ignore lines, blank where the original had none to give
	Name    string // the file it stands for, to report a match with
}

// RulePath is a path to match: slash-separated, relative to the top. Also
// holds other spellings of the same name.
type RulePath struct {
	Path  string
	IsDir bool
	Also  []string
}

// RuleMatch is the answer for one RulePath.
type RuleMatch struct {
	Ignored   bool
	Rule      string // "<Name>:<line>" of a pattern that ignores it
	Unchecked error  // why it could not be asked about
}

// MatchRules says which of paths each layer of .gitignore files would ignore
// if they were the only ignore rules there were; a path is ignored when any
// layer ignores it. Layers are matched apart from one another, so a negation
// takes nothing back from another layer.
//
// Within a layer a path with several spellings is ignored when one of them is
// and none is excepted by a negation. A negation hitting one spelling counts
// when that spelling is the composed one, which git itself would ask about,
// or when the negation is not plain ASCII and so was written for that name:
// "!cle*" hits a decomposed "cle<accent>" only as an accident of the form.
//
// git does the matching, so no pattern is rewritten: in a repository made for
// the call in a private temporary folder, holding the layer's files and the
// paths' folders, empty. No ignore file of worktree, the repository or the
// user is read there, and no configuration but worktree's core.ignoreCase
// and core.precomposeunicode. It is removed before MatchRules returns. It
// makes one call per layer however many paths there are.
//
// A path too long to be laid out there is left Unchecked. Anything else that
// stops the matching is an error, among it a temporary folder that takes two
// names for one: a rule file would be lost without a trace.
//
// These calls bypass CommandRunner, as runNetwork does: paths go in on stdin,
// and ctx must reach the real process.
func (g *Git) MatchRules(ctx context.Context, worktree string, layers [][]RuleFile, paths []RulePath) ([]RuleMatch, error) {
	matches := make([]RuleMatch, len(paths))
	if len(layers) == 0 || len(paths) == 0 {
		return matches, nil
	}
	config, err := matchingConfig(ctx, worktree)
	if err != nil {
		return nil, err
	}

	tmp, err := scratchDir(worktree)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	scratch := &scratchRepo{dir: filepath.Join(tmp, "repo"), folders: map[string]bool{}}
	if err := os.Mkdir(scratch.dir, 0o700); err != nil {
		return nil, err
	}
	env := isolatedEnv(tmp)
	if _, err := runBounded(ctx, scratch.dir, "", env, "init", "-q", "--template="); err != nil {
		return nil, fmt.Errorf("git init: %w", err)
	}
	names, of, err := scratch.layOut(ctx, paths, matches)
	if err != nil {
		return nil, err
	}

	config = append(config, "-c", "core.excludesFile="+filepath.Join(tmp, "none"))
	for _, layer := range layers {
		written, err := scratch.writeRules(ctx, layer, paths, matches)
		if err != nil {
			return nil, err
		}
		answers, err := checkIgnore(ctx, scratch.dir, env, config, names)
		if err != nil {
			return nil, err
		}
		weigh(answers, names, of, written, matches)
		for _, f := range written {
			if err := os.Remove(f.path); err != nil {
				return nil, err
			}
		}
	}
	return matches, nil
}

// weigh adds one layer's answers to matches.
func weigh(answers []ignoreAnswer, names []string, of []int, written map[string]*writtenRules, matches []RuleMatch) {
	spellings := map[int]int{}
	for _, i := range of {
		spellings[i]++
	}
	ignored, excepted := map[int]string{}, map[int]bool{}
	for n, a := range answers {
		i := of[n]
		switch {
		case a.source == "":
		case strings.HasPrefix(a.pattern, "!"):
			if spellings[i] == 1 || norm.NFC.IsNormalString(names[n]) || !isASCII(a.pattern) {
				excepted[i] = true
			}
		default:
			ignored[i] = written[norm.NFC.String(a.source)].rule(a.line)
		}
	}
	for i, rule := range ignored {
		if !excepted[i] && !matches[i].Ignored {
			matches[i].Ignored, matches[i].Rule = true, rule
		}
	}
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf })
}

// scratchRepo is the throwaway repository and the folders made in it.
type scratchRepo struct {
	dir     string
	folders map[string]bool // composed form of each folder made
}

// mkdir makes the folder rel and those above it. Meeting a folder it did not
// make, under this spelling or its composed or decomposed one, means the disk
// takes two names for one.
func (s *scratchRepo) mkdir(rel string) error {
	for i := 1; i <= len(rel); i++ {
		if i < len(rel) && rel[i] != '/' {
			continue
		}
		key := norm.NFC.String(rel[:i])
		if s.folders[key] {
			continue
		}
		if err := os.Mkdir(filepath.Join(s.dir, rel[:i]), 0o700); err != nil {
			return sameName(rel[:i], err)
		}
		s.folders[key] = true
	}
	return nil
}

// sameName explains err when it says that rel is taken by another name.
func sameName(rel string, err error) error {
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("the temporary folder's disk takes %q for another name; set TMPDIR to a case-sensitive one", rel)
	}
	return err
}

func tooLong() error {
	return fmt.Errorf("too long for the temporary folder: %w", syscall.ENAMETOOLONG)
}

// layOut makes the folders of paths, as git tells a folder from a file by
// looking: "x/" patterns match only what it finds to be one. It returns the
// names to ask about and the path each is a spelling of.
func (s *scratchRepo) layOut(ctx context.Context, paths []RulePath, matches []RuleMatch) (names []string, of []int, err error) {
	for i, p := range paths {
		if ctx.Err() != nil {
			return nil, nil, context.Cause(ctx)
		}
		for _, name := range append([]string{p.Path}, p.Also...) {
			if p.IsDir {
				switch err := s.mkdir(name); {
				case errors.Is(err, syscall.ENAMETOOLONG):
					matches[i].Unchecked = tooLong()
				case err != nil:
					return nil, nil, err
				}
			}
			names, of = append(names, name), append(of, i)
		}
	}
	// A file found there is a folder of another name.
	for n, name := range names {
		if !paths[of[n]].IsDir {
			if _, err := os.Lstat(filepath.Join(s.dir, name)); err == nil {
				return nil, nil, sameName(name, fs.ErrExist)
			}
		}
	}
	return names, of, nil
}

// writtenRules is one .gitignore of the scratch repository and where in it
// each RuleFile starts.
type writtenRules struct {
	path    string
	content strings.Builder
	starts  []int // lines before each file
	names   []string
}

func (w *writtenRules) rule(line int) string {
	if w == nil {
		return ""
	}
	for i := len(w.starts) - 1; i >= 0; i-- {
		if line > w.starts[i] {
			return fmt.Sprintf("%s:%d", w.names[i], line-w.starts[i])
		}
	}
	return ""
}

// writeRules puts a layer's .gitignore files in place and returns them by
// their composed slash path. Files for one folder are joined. One too long to
// be written leaves what it governs Unchecked.
func (s *scratchRepo) writeRules(ctx context.Context, layer []RuleFile, paths []RulePath, matches []RuleMatch) (map[string]*writtenRules, error) {
	byDir := map[string]*writtenRules{}
	var dirs []string
	for _, r := range layer {
		w := byDir[r.Dir]
		if w == nil {
			w = &writtenRules{path: filepath.Join(s.dir, r.Dir, ".gitignore")}
			byDir[r.Dir], dirs = w, append(dirs, r.Dir)
		}
		w.starts = append(w.starts, strings.Count(w.content.String(), "\n"))
		w.names = append(w.names, r.Name)
		w.content.WriteString(r.Content + "\n")
	}
	written := map[string]*writtenRules{}
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		w, file := byDir[dir], path.Join(dir, ".gitignore")
		err := s.mkdir(dir)
		if err == nil {
			err = createFile(w.path, w.content.String())
		}
		switch {
		case errors.Is(err, syscall.ENAMETOOLONG):
			for i, p := range paths {
				if dir == "" || p.Path == dir || strings.HasPrefix(p.Path, dir+"/") {
					matches[i].Unchecked = tooLong()
				}
			}
		case err != nil:
			return nil, sameName(file, err)
		default:
			written[norm.NFC.String(file)] = w
		}
	}
	return written, nil
}

// createFile writes a file that must not be there yet.
func createFile(name, content string) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	return errors.Join(err, f.Close())
}

// matchingConfig returns, as -c options, the settings of the worktree at dir
// that change how a pattern matches.
func matchingConfig(ctx context.Context, dir string) ([]string, error) {
	values := map[string]string{"core.ignorecase": "false", "core.precomposeunicode": "false"}
	out, err := runBounded(ctx, dir, "", nil, "config", "-z", "--bool", "--get-regexp",
		`^core\.(ignorecase|precomposeunicode)$`)
	if err != nil && !exitedWith(err, 1) {
		return nil, fmt.Errorf("git config: %w", err)
	}
	// "<key>\n<value>" records, the last one for a key winning.
	for _, record := range strings.Split(out, "\x00") {
		if key, value, ok := strings.Cut(record, "\n"); ok {
			values[key] = value
		}
	}
	return []string{
		"-c", "core.ignoreCase=" + values["core.ignorecase"],
		"-c", "core.precomposeunicode=" + values["core.precomposeunicode"],
	}, nil
}

// scratchDir makes a private temporary folder, refusing one that would be
// inside worktree or a hub.
func scratchDir(worktree string) (string, error) {
	parent := resolved(os.TempDir())
	inside := strings.HasPrefix(parent+string(os.PathSeparator), resolved(worktree)+string(os.PathSeparator))
	for dir := parent; !inside; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "hop.json")); err == nil {
			inside = true
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	if inside {
		return "", fmt.Errorf("temporary folder %s is inside a worktree or hub; set TMPDIR to one that is not", parent)
	}
	return os.MkdirTemp(parent, "git-hop-rules-")
}

// resolved is path made absolute, with its symlinks followed as far as that
// can be told. A relative TMPDIR is under the current directory.
func resolved(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// isolatedEnv is this process's environment with home for its home and
// nothing that would point git at a repository or a configuration, or change
// how it reads a path.
func isolatedEnv(home string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "HOME" || name == "XDG_CONFIG_HOME":
		case strings.HasPrefix(name, "GIT_") && name != "GIT_EXEC_PATH":
		default:
			env = append(env, kv)
		}
	}
	return append(env, "HOME="+home, "XDG_CONFIG_HOME="+home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(home, "none"))
}

// ignoreAnswer is one record of `check-ignore -v`; an empty source means no
// rule matched.
type ignoreAnswer struct {
	source  string
	line    int
	pattern string
}

// checkIgnore asks which rule of the repository at repo decides each path.
func checkIgnore(ctx context.Context, repo string, env, config, paths []string) ([]ignoreAnswer, error) {
	var in strings.Builder
	for _, p := range paths {
		// A leading ':' is pathspec magic even on stdin, and magic git
		// rejects kills the whole call.
		if strings.HasPrefix(p, ":") {
			p = "./" + p
		}
		in.WriteString(p)
		in.WriteByte(0)
	}

	// -z gives NUL-separated fields with nothing quoted; --non-matching one
	// record per path, in order.
	args := append(append([]string{}, config...),
		"check-ignore", "-z", "--stdin", "-v", "--non-matching", "--no-index")
	out, err := runBounded(ctx, repo, in.String(), env, args...)
	// Exit status 1 says that no path matches a rule.
	if err != nil && !exitedWith(err, 1) {
		return nil, fmt.Errorf("git check-ignore: %w", err)
	}

	// Each record is <source> <line> <pattern> <path>.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(fields) != 4*len(paths) {
		return nil, fmt.Errorf("git check-ignore: %d fields for %d paths", len(fields), len(paths))
	}
	answers := make([]ignoreAnswer, len(paths))
	for i := range answers {
		source, line, pattern := fields[4*i], fields[4*i+1], fields[4*i+2]
		if source == "" {
			continue
		}
		n, err := strconv.Atoi(line)
		if err != nil {
			return nil, fmt.Errorf("git check-ignore: bad line number %q", line)
		}
		answers[i] = ignoreAnswer{source: source, line: n, pattern: pattern}
	}
	return answers, nil
}

// IgnoreFiles returns the ignore files of the worktree at dir that are not
// .gitignore files: the repository's info/exclude and the user's excludes
// file. Either may not exist.
func (g *Git) IgnoreFiles(ctx context.Context, dir string) ([]string, error) {
	exclude, err := runBounded(ctx, dir, "", nil, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return nil, fmt.Errorf("git rev-parse: %w", err)
	}
	global, err := runBounded(ctx, dir, "", nil, "config", "--path", "--get", "core.excludesFile")
	switch {
	case exitedWith(err, 1): // unset: git's default
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			config = filepath.Join(os.Getenv("HOME"), ".config")
		}
		global = filepath.Join(config, "git", "ignore")
	case err != nil:
		return nil, fmt.Errorf("git config: %w", err)
	}

	var files []string
	for _, f := range []string{exclude, global} {
		f = strings.TrimSuffix(f, "\n")
		if f == "" {
			continue
		}
		if !filepath.IsAbs(f) {
			f = filepath.Join(dir, f)
		}
		files = append(files, f)
	}
	return files, nil
}

// PrecomposesUnicode reports whether git in the worktree at dir composes the
// names it reads from disk (core.precomposeunicode, set on macOS). It does
// not do so for the paths check-ignore is given on stdin.
func (g *Git) PrecomposesUnicode(ctx context.Context, dir string) (bool, error) {
	out, err := runBounded(ctx, dir, "", nil, "config", "--bool", "--get", "core.precomposeunicode")
	if exitedWith(err, 1) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("git config: %w", err)
	}
	return strings.TrimSpace(out) == "true", nil
}

// runBounded runs git in dir until ctx is done, feeding it stdin, with env
// for its environment (nil: this process's). The error holds the exit status
// and what git said, not the command line.
func runBounded(ctx context.Context, dir, stdin string, env []string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
	c.Env = env
	c.Stdin = strings.NewReader(stdin)
	afterStart := configureProcessGroup(c)
	c.WaitDelay = 2 * time.Second

	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	if err := c.Start(); err != nil {
		return "", err
	}
	afterStart()
	err := c.Wait()
	switch {
	case ctx.Err() != nil:
		return "", context.Cause(ctx)
	case err == nil:
		return stdout.String(), nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
	}
	return stdout.String(), err
}

// exitedWith reports whether err is a process exit with the given status.
func exitedWith(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}
