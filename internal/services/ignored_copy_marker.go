package services

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
	"golang.org/x/text/unicode/norm"
	"hop.top/git/internal/git"
)

// IgnoredCopyMarker, placed on a comment line directly above a pattern in
// any ignore file (.gitignore at any depth, .git/info/exclude, the global
// excludes file), keeps every file and folder that pattern ignores out of
// the copy `git hop add` performs. Example:
//
//	# task-tracker state lives in the hub, never per worktree
//	#-hop-#
//	.tlc/
//
// The marker cannot share the pattern's own line: git only treats `#` as a
// comment at the start of a line, so `.tlc/ #-hop-#` would become a pattern
// matching a path literally named ".tlc/ #-hop-#" and stop ignoring .tlc/.
// The comment block above the pattern is the nearest place git leaves free.
const IgnoredCopyMarker = "#-hop-#"

// markerWarningNames caps the paths one warning names.
const markerWarningNames = 20

// ignoreSource is an ignore file that holds the marker: the folder its
// patterns are relative to, and its text.
type ignoreSource struct {
	dir     string // slash-separated, empty for the top
	content string
	name    string // the file, as skips name it
}

// unreadSource is an ignore file that could not be read or located, and the
// folder it governs.
type unreadSource struct {
	dir string
	err error
}

func (u unreadSource) governs(rel string) bool {
	return u.dir == "" || rel == u.dir || strings.HasPrefix(rel, u.dir+"/")
}

// verdict is why a path is not to be copied.
type verdict struct {
	reason SkipReason
	rule   string // the marked pattern, for SkipMarked
}

func (v verdict) skip(rel string) IgnoredSkip {
	s := IgnoredSkip{Path: rel, Reason: v.reason}
	if v.rule != "" {
		s.Rules = []string{v.rule}
	}
	return s
}

// markerCheckTimeout bounds the whole check, however many calls it takes. A
// variable so tests can shorten it.
var markerCheckTimeout = 30 * time.Second

// checkMarks returns the verdicts on everything the plans would copy, and the
// first reason any could not be checked. A signal cuts the check short, once
// what it laid out is removed, and is returned.
func checkMarks(fs afero.Fs, g StatusRunner, worktreePath string, entries []string, scan *treeScan, plans []*entryPlan) (map[string]verdict, os.Signal, error) {
	var verdicts map[string]verdict
	var failure error
	sig := Interruptible(func(ctx context.Context) {
		ctx, cancel := context.WithTimeoutCause(ctx, markerCheckTimeout,
			fmt.Errorf("gave up after %s", markerCheckTimeout))
		defer cancel()
		sources, unread := markerSources(ctx, fs, g, worktreePath, entries, scan)
		if len(sources) == 0 && len(unread) == 0 {
			return
		}
		var paths []git.RulePath
		for _, p := range plans {
			if p.node != nil {
				paths = p.node.paths(paths)
				// A target/ left out is asked about by its own name,
				// nothing below it, so a marked one says so.
				for _, dir := range p.cargo {
					paths = append(paths, git.RulePath{Path: dir, IsDir: true})
				}
			} else {
				paths = append(paths, git.RulePath{Path: p.rel, IsDir: p.isDir})
			}
		}
		verdicts, failure = markVerdicts(ctx, g, worktreePath, sources, unread, paths)
	})
	return verdicts, sig, failure
}

// utf8BOM is the byte order mark as UTF-8.
var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// readGitignore is readMarkerSource for a .gitignore of the worktree: a
// folder of that name is no ignore file to git.
func readGitignore(fs afero.Fs, file, dir, name string) (ignoreSource, bool, error) {
	if info, err := fs.Stat(file); err == nil && info.IsDir() {
		return ignoreSource{}, false, nil
	}
	return readMarkerSource(fs, file, dir, name)
}

// readMarkerSource reads the ignore file at file and says whether it holds
// the marker. A file that is not there holds none.
func readMarkerSource(fs afero.Fs, file, dir, name string) (ignoreSource, bool, error) {
	data, err := afero.ReadFile(fs, file)
	if os.IsNotExist(err) {
		return ignoreSource{}, false, nil
	} else if err != nil {
		return ignoreSource{}, false, fmt.Errorf("could not read %s: %w", file, err)
	}
	// git skips a byte order mark, which would hide a marker on the first
	// line.
	content := string(bytes.TrimPrefix(data, utf8BOM))
	source := ignoreSource{dir: dir, content: content, name: name}
	return source, strings.Contains(content, IgnoredCopyMarker), nil
}

// markerSources returns every ignore file that holds the marker and could
// bear on entries: the .gitignore of each folder above one, those found
// inside them, info/exclude and the excludes file. Those that could not be
// read or located cannot be ruled out, and are returned apart.
func markerSources(ctx context.Context, fs afero.Fs, g StatusRunner, worktreePath string, entries []string, scan *treeScan) ([]ignoreSource, []unreadSource) {
	sources, unread := scan.sources, scan.unread
	add := func(source ignoreSource, marked bool, err error, dir string) {
		if err != nil {
			unread = append(unread, unreadSource{dir: dir, err: err})
		} else if marked {
			sources = append(sources, source)
		}
	}

	seen := map[string]bool{}
	for _, rel := range entries {
		if ctx.Err() != nil {
			return sources, append(unread, unreadSource{err: context.Cause(ctx)})
		}
		for dir := path.Dir(rel); !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true
			under := dir
			if under == "." {
				under = ""
			}
			source, marked, err := readGitignore(fs,
				filepath.Join(worktreePath, dir, ".gitignore"), under, path.Join(dir, ".gitignore"))
			add(source, marked, err, under)
		}
	}
	files, err := g.IgnoreFiles(ctx, worktreePath)
	if err != nil {
		return sources, append(unread, unreadSource{err: err})
	}
	for _, f := range files {
		source, marked, err := readMarkerSource(fs, f, "", f)
		add(source, marked, err, "")
	}
	return sources, unread
}

// markedRules cuts an ignore file down to its marked patterns and the
// negations below the first of them, which are their exceptions. Other lines
// are left blank, so that the rest keep their numbers. It returns nothing
// when no pattern is marked.
func markedRules(content string) (rules string, negates bool) {
	lines := strings.Split(content, "\n")
	kept := make([]string, len(lines))
	marked := false
	for i, line := range lines {
		switch {
		case strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "!"):
			if marked {
				kept[i], negates = line, true
			}
		case patternMarked(lines, i+1):
			kept[i], marked = line, true
		}
	}
	if !marked {
		return "", false
	}
	return strings.Join(kept, "\n"), negates
}

// ruleLayers arranges sources for matching. A file with exceptions is matched
// on its own, so that they apply to nothing but its own patterns; the rest
// are matched together.
func ruleLayers(sources []ignoreSource) [][]git.RuleFile {
	var together []git.RuleFile
	var layers [][]git.RuleFile
	for _, s := range sources {
		rules, negates := markedRules(s.content)
		switch file := (git.RuleFile{Dir: s.dir, Content: rules, Name: s.name}); {
		case rules == "":
		case negates:
			layers = append(layers, []git.RuleFile{file})
		default:
			together = append(together, file)
		}
	}
	if together != nil {
		layers = append(layers, together)
	}
	return layers
}

// markVerdicts says which of paths are not to be copied: SkipMarked for those
// the marked patterns ignore, wherever they are and whatever other rule
// ignores them too. SkipUnverified is for those that cannot be told: under an
// ignore file that could not be read, too long to be asked about, or all of
// them when git fails. The error is the first such reason.
//
// git does the matching rather than a re-implementation of gitignore here:
// anchoring, "**", escapes and negations are easy to get subtly wrong.
func markVerdicts(ctx context.Context, g StatusRunner, worktreePath string, sources []ignoreSource, unread []unreadSource, paths []git.RulePath) (map[string]verdict, error) {
	verdicts := map[string]verdict{}
	paths = askedNames(ctx, g, worktreePath, paths)
	matches, err := g.MatchRules(ctx, worktreePath, ruleLayers(sources), paths)
	if err != nil {
		for _, p := range paths {
			verdicts[p.Path] = verdict{reason: SkipUnverified}
		}
		return verdicts, err
	}
	var first error
	if len(unread) > 0 {
		first = unread[0].err
	}
	for i, p := range paths {
		if matches[i].Ignored {
			verdicts[p.Path] = verdict{reason: SkipMarked, rule: matches[i].Rule}
			continue
		}
		unsure := matches[i].Unchecked
		for _, u := range unread {
			if u.governs(p.Path) {
				unsure = u.err
			}
		}
		if unsure != nil {
			verdicts[p.Path] = verdict{reason: SkipUnverified}
			if first == nil {
				first = unsure
			}
		}
	}
	return verdicts, first
}

// askedNames adds to paths the other ways of writing their names. Where git
// composes the names it reads from disk, a name that is not plain ASCII is
// asked about as it is on disk, composed and decomposed: check-ignore takes
// what it is given, and a pattern may be written either way. When in doubt
// whether git does, all are asked.
func askedNames(ctx context.Context, g StatusRunner, worktreePath string, paths []git.RulePath) []git.RulePath {
	composes, known := false, false
	for i, p := range paths {
		if isASCII(p.Path) {
			continue
		}
		if !known {
			on, err := g.PrecomposesUnicode(ctx, worktreePath)
			composes, known = on || err != nil, true
		}
		if !composes {
			break
		}
		for _, form := range []norm.Form{norm.NFC, norm.NFD} {
			if other := form.String(p.Path); other != p.Path {
				paths[i].Also = append(paths[i].Also, other)
			}
		}
	}
	return paths
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= utf8.RuneSelf })
}

// patternMarked reports whether the comment block directly above the
// 1-based pattern line contains IgnoredCopyMarker. The block is the run of
// `#` lines immediately preceding the pattern; a blank line or another
// pattern ends it, so a marker further up never leaks onto later rules.
func patternMarked(lines []string, line int) bool {
	for i := line - 2; i >= 0 && i < len(lines); i-- {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "#") {
			return false
		}
		if strings.Contains(l, IgnoredCopyMarker) {
			return true
		}
	}
	return false
}

// unverifiedWarning is the one warning for everything left behind because it
// could not be checked, or "" when nothing was.
func unverifiedWarning(skipped []IgnoredSkip, cause error, srcWorktree string) string {
	var names []string
	for _, s := range skipped {
		if s.Reason == SkipUnverified {
			names = append(names, s.Path)
		}
	}
	if len(names) == 0 {
		return ""
	}
	more := ""
	if n := len(names) - markerWarningNames; n > 0 {
		names, more = names[:markerWarningNames], fmt.Sprintf(" and %d more", n)
	}
	return fmt.Sprintf("could not check ignore rules for %s markers (%v); not copied: %s%s. Copy what you need from %s",
		IgnoredCopyMarker, cause, strings.Join(names, ", "), more, srcWorktree)
}
