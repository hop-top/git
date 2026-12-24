package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ignoreTimeout bounds the git calls that answer questions about ignore
// rules; they read local files only. A variable so tests can shorten it.
var ignoreTimeout = 30 * time.Second

// IgnoreMatch is the rule that decided a path, as `git check-ignore -v`
// reports it. The zero value means no rule matched.
type IgnoreMatch struct {
	Source  string // ignore file, relative to the directory asked in or absolute
	Line    int    // 1-based line in Source
	Pattern string // a leading "!" marks a negation
}

// CheckIgnore returns, for each of paths and in their order, the ignore rule
// that decides it in the worktree at dir. It makes one git call however many
// paths there are.
//
// It bypasses CommandRunner, as runNetwork does: the paths go in on stdin,
// and the deadline must wrap the real process.
func (g *Git) CheckIgnore(dir string, paths []string) ([]IgnoreMatch, error) {
	if len(paths) == 0 {
		return nil, nil
	}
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
	// record per path; --no-index stops an index entry from masking a rule.
	out, err := runBounded(dir, in.String(),
		"check-ignore", "-z", "--stdin", "-v", "--non-matching", "--no-index")
	// Exit status 1 says that no path matches a rule.
	if err != nil && !exitedWith(err, 1) {
		return nil, fmt.Errorf("git check-ignore: %w", err)
	}

	// Each record is <source> <line> <pattern> <path>.
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(fields) != 4*len(paths) {
		return nil, fmt.Errorf("git check-ignore: %d fields for %d paths", len(fields), len(paths))
	}
	matches := make([]IgnoreMatch, len(paths))
	for i := range matches {
		source, line, pattern := fields[4*i], fields[4*i+1], fields[4*i+2]
		if source == "" {
			continue
		}
		n, err := strconv.Atoi(line)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("git check-ignore: bad line number %q", line)
		}
		matches[i] = IgnoreMatch{Source: source, Line: n, Pattern: pattern}
	}
	return matches, nil
}

// IgnoreFiles returns the ignore files of the worktree at dir that are not
// .gitignore files: the repository's info/exclude and the user's excludes
// file. Either may not exist.
func (g *Git) IgnoreFiles(dir string) ([]string, error) {
	exclude, err := runBounded(dir, "", "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return nil, fmt.Errorf("git rev-parse: %w", err)
	}
	global, err := runBounded(dir, "", "config", "--path", "--get", "core.excludesFile")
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
func (g *Git) PrecomposesUnicode(dir string) (bool, error) {
	out, err := runBounded(dir, "", "config", "--bool", "--get", "core.precomposeunicode")
	if exitedWith(err, 1) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("git config: %w", err)
	}
	return strings.TrimSpace(out) == "true", nil
}

// runBounded runs git in dir under ignoreTimeout, feeding it stdin. The
// error holds the exit status and what git said, not the command line.
func runBounded(dir, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ignoreTimeout)
	defer cancel()

	c := exec.CommandContext(ctx, "git", args...)
	c.Dir = dir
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
	case ctx.Err() == context.DeadlineExceeded:
		return "", fmt.Errorf("timed out after %s", ignoreTimeout)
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
