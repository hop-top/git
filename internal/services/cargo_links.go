package services

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// linkLeavesError is a link in a source's target/ that does not lead to a
// place in it: in the clone it would still lead there, and a build would
// write through it.
type linkLeavesError struct {
	link string // below the project folder, then below the worktree root
	to   string // where it leads
}

func (e *linkLeavesError) Error() string {
	return "its target/ has a link that leads out of it: " + e.link + " -> " + e.to
}

// in names the link from the worktree root, project being the folder below
// it that holds target/, and returns the refusal.
func (e *linkLeavesError) in(project string) string {
	e.link = filepath.Join(project, e.link)
	return e.Error()
}

// outwardLink returns a *linkLeavesError for the first link in target that
// leads out of it, so a source is refused before any file of it is cloned.
func outwardLink(target string) error {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	return filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink == 0 {
			return err
		}
		rel, err := filepath.Rel(target, path)
		if err != nil {
			return err
		}
		// Only whether the link stays inside matters here, not what it
		// becomes.
		_, err = clonedLink(target, resolved, rel, target)
		return err
	})
}

// noneReused is why a clone with every unit left out is not made.
func noneReused(source string, getenv func(string) string) string {
	reason := "every unit built there recorded paths of that worktree, so none could be reused"
	if home := getenv("CARGO_HOME"); home != "" {
		within, err := filepath.Rel(resolvedOr(source), resolvedOr(home))
		if err == nil && filepath.IsLocal(within) {
			reason += " (CARGO_HOME is inside it)"
		}
	}
	return reason
}

func resolvedOr(path string) string {
	if resolved, err := resolveExisting(path); err == nil {
		return resolved
	}
	return path
}

// hasUnits reports whether any profile folder of target has a unit.
func hasUnits(target string) (bool, error) {
	for _, profile := range cargoProfileDirs(target) {
		units, err := os.ReadDir(filepath.Join(profile, ".fingerprint"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if len(units) > 0 {
			return true, nil
		}
	}
	return false, nil
}
