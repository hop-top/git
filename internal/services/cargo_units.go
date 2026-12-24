package services

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A cloned unit is fresh while the files its record names are unchanged.
// A record naming a file of the worktree it was built in (a build script
// that found it through OUT_DIR and printed rerun-if-changed for it, an
// absolute include) keeps watching that file, and keeps that worktree's
// output. Such units are left out, so Cargo builds them again here.

// dropSourceUnits removes from the cloned target the units whose build
// script output or dep-info names a path in the worktree root, other than
// in the source's own target, and returns their names.
func dropSourceUnits(clone, root, target string) ([]string, error) {
	roots, targets := spellings(root), spellings(target)
	dropped := map[string]bool{}
	for _, profile := range cargoProfileDirs(clone) {
		records, err := unitRecords(profile)
		if err != nil {
			return nil, err
		}
		stale := map[string]bool{}
		for unit, files := range records {
			for _, file := range files {
				data, err := os.ReadFile(file)
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if namesPath(data, roots, targets) {
					stale[unit] = true
				}
			}
		}
		for unit := range stale {
			for _, dir := range []string{"build", ".fingerprint"} {
				if err := removeTree(filepath.Join(profile, dir, unit)); err != nil {
					return nil, err
				}
			}
			dropped[unit] = true
		}
	}
	return slices.Sorted(maps.Keys(dropped)), nil
}

// unitRecords are the files of each unit of a profile folder that name what
// Cargo checks: build/<unit>/output and .fingerprint/<unit>/dep-*.
func unitRecords(profile string) (map[string][]string, error) {
	records := map[string][]string{}
	for _, dir := range []string{"build", ".fingerprint"} {
		units, err := os.ReadDir(filepath.Join(profile, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, unit := range units {
			path := filepath.Join(profile, dir, unit.Name())
			if dir == "build" {
				records[unit.Name()] = append(records[unit.Name()], filepath.Join(path, "output"))
				continue
			}
			files, err := os.ReadDir(path)
			if err != nil {
				continue
			}
			for _, f := range files {
				if strings.HasPrefix(f.Name(), "dep-") {
					records[unit.Name()] = append(records[unit.Name()], filepath.Join(path, f.Name()))
				}
			}
		}
	}
	return records, nil
}

// spellings are path as given and with its links resolved: Cargo records
// whichever the build saw.
func spellings(path string) []string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil && resolved != path {
		return []string{path, resolved}
	}
	return []string{path}
}

// namesPath reports whether data names one of roots or something below it,
// outside targets.
func namesPath(data []byte, roots, targets []string) bool {
	for _, root := range roots {
		for at := 0; ; {
			i := bytes.Index(data[at:], []byte(root))
			if i < 0 {
				break
			}
			found := data[at+i:]
			at += i + len(root)
			// <root>-other is another directory.
			if len(found) > len(root) && isNameByte(found[len(root)]) {
				continue
			}
			if !slices.ContainsFunc(targets, func(t string) bool { return staysBelow(found, t) }) {
				return true
			}
		}
	}
	return false
}

// staysBelow reports whether the path data begins with leads below dir. A
// record ends a path with a newline or a NUL; ".." can lead out of dir again.
func staysBelow(data []byte, dir string) bool {
	if end := bytes.IndexAny(data, "\n\r\x00"); end >= 0 {
		data = data[:end]
	}
	return strings.HasPrefix(filepath.Clean(string(data)), dir+string(filepath.Separator))
}

func isNameByte(b byte) bool {
	return b == '-' || b == '_' || b == '.' ||
		('0' <= b && b <= '9') || ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z')
}
