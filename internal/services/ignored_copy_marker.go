package services

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/spf13/afero"
	"golang.org/x/text/unicode/norm"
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

// markersPossible reports whether some ignore file that applies to entries,
// outside them, holds the marker. It errs towards true: a file that cannot
// be read, or located, might hold it.
func markersPossible(fs afero.Fs, g StatusRunner, worktreePath string, entries []string) bool {
	seen := map[string]bool{}
	for _, rel := range entries {
		for dir := path.Dir(rel); !seen[dir]; dir = path.Dir(dir) {
			seen[dir] = true
			if mayHoldMarker(fs, filepath.Join(worktreePath, dir, ".gitignore")) {
				return true
			}
		}
	}
	files, err := g.IgnoreFiles(worktreePath)
	if err != nil {
		return true
	}
	for _, f := range files {
		if mayHoldMarker(fs, f) {
			return true
		}
	}
	return false
}

func mayHoldMarker(fs afero.Fs, file string) bool {
	data, err := afero.ReadFile(fs, file)
	if err != nil {
		return !os.IsNotExist(err)
	}
	return strings.Contains(string(data), IgnoredCopyMarker)
}

// utf8BOM is the byte order mark as UTF-8.
var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// markVerdicts says which of paths are not to be copied: SkipMarked for
// those whose deciding rule carries the marker, SkipUnverified for those git
// or the ignore file could not answer for. The error is the first reason for
// the latter.
//
// It asks git which rule decides each path rather than re-implementing
// gitignore matching: precedence between nested files, negations, and the
// global excludes file are git's business and easy to get subtly wrong.
func markVerdicts(fs afero.Fs, g StatusRunner, worktreePath string, paths []string) (map[string]SkipReason, error) {
	verdicts := map[string]SkipReason{}
	asked, of := askedNames(g, worktreePath, paths)
	matches, err := g.CheckIgnore(worktreePath, asked)
	if err != nil {
		for _, p := range paths {
			verdicts[p] = SkipUnverified
		}
		return verdicts, err
	}

	// Ignore files are read once each, however many paths point at them.
	lines := map[string][]string{}
	unreadable := map[string]bool{}
	var firstErr error
	for i, m := range matches {
		p := paths[of[i]]
		// A negation ignores nothing.
		if m.Line == 0 || strings.HasPrefix(m.Pattern, "!") {
			continue
		}
		src := m.Source
		if !filepath.IsAbs(src) {
			src = filepath.Join(worktreePath, src)
		}
		content, ok := lines[src]
		if !ok {
			data, err := afero.ReadFile(fs, src)
			if err != nil {
				unreadable[src] = true
				if firstErr == nil {
					firstErr = fmt.Errorf("could not read %s: %w", m.Source, err)
				}
			}
			// git skips a byte order mark, which would hide a marker on
			// the first line.
			content = strings.Split(string(bytes.TrimPrefix(data, utf8BOM)), "\n")
			lines[src] = content
		}
		// A marked answer to any spelling of the path wins.
		switch {
		case unreadable[src]:
			if verdicts[p] != SkipMarked {
				verdicts[p] = SkipUnverified
			}
		case patternMarked(content, m.Line):
			verdicts[p] = SkipMarked
		}
	}
	return verdicts, firstErr
}

// askedNames returns the names to ask git about for paths, and for each the
// index of the path it stands for. Where git composes the names it reads from
// disk, a name that is not plain ASCII is asked about as it is on disk,
// composed and decomposed: check-ignore takes what it is given, and a pattern
// may be written either way. When in doubt whether git does, all are asked.
func askedNames(g StatusRunner, worktreePath string, paths []string) ([]string, []int) {
	asked := make([]string, 0, len(paths))
	of := make([]int, 0, len(paths))
	composes, known := false, false
	for i, p := range paths {
		asked, of = append(asked, p), append(of, i)
		if isASCII(p) {
			continue
		}
		if !known {
			on, err := g.PrecomposesUnicode(worktreePath)
			composes, known = on || err != nil, true
		}
		if !composes {
			continue
		}
		for _, form := range []norm.Form{norm.NFC, norm.NFD} {
			if other := form.String(p); other != p {
				asked, of = append(asked, other), append(of, i)
			}
		}
	}
	return asked, of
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
