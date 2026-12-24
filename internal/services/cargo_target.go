// cargo_target.go gives a new worktree a copy-on-write clone of a sibling
// worktree's Cargo target/, so a build there reuses the dependencies
// already compiled. It works on the real filesystem only: clones have no
// meaning on any other.
package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"hop.top/git/internal/filelock"
	"hop.top/git/internal/reflink"
	"hop.top/git/internal/state"
)

// cargoCacheTag opens the CACHEDIR.TAG Cargo writes in its target/.
const cargoCacheTag = "Signature: 8a477f597d28d172789f06886806bc55"

// CargoTargetRequest asks for a target/ in the Cargo project of a new
// worktree.
//
// What is in a target/ is run by the builds that reuse it (build scripts,
// procedural macros, binaries), so a source is trusted as much as running
// its code would be. By default only the worktree Dest was created from
// and the default branch's are sources; a fork's worktree never is, nor a
// target/ that could have arrived with a checkout.
type CargoTargetRequest struct {
	// Dest is the new worktree.
	Dest string
	// Project is the Cargo project's folder below a worktree's root, "" for
	// the root itself.
	Project string
	// Preferred is the worktree Dest forks from, "" if none. It is used
	// before any other that qualifies, and only when Dest's branch holds
	// its commit (else Dest was not created from it).
	Preferred string
	// DefaultBranch names the branch whose worktree is a source too.
	DefaultBranch string
	// Siblings are the hub's worktrees.
	Siblings []string
	// UseSiblings makes every sibling a source.
	UseSiblings bool
	// Forks are the worktrees holding a fork's branch.
	Forks []string
	// Git runs git in a directory.
	Git StatusRunner
	// Clone makes dst, which does not exist, a copy-on-write clone of the
	// file src with its mode and modification time (reflink.File). It
	// wraps reflink.ErrUnsupported where it cannot, and never copies.
	Clone func(src, dst string) error
	// Getenv reads the environment (os.Getenv).
	Getenv func(string) string
}

// CargoTargetResult is what CloneCargoTarget did: the worktree cloned
// from, or why nothing was cloned. Both are empty for a folder that is not
// a Cargo project.
type CargoTargetResult struct {
	Source  string
	Skipped string
	// Rebuild are the units left out of the clone because their records
	// name files of Source.
	Rebuild []string
}

type cargoSource struct {
	path      string
	preferred bool
	fallback  bool // the default branch's worktree
	built     time.Time
}

// CloneCargoTarget clones the project's target/ into Dest from a worktree
// whose Cargo.lock is byte-identical and whose target/ Cargo built. The
// target appears complete or not at all: the clone is made in the
// repository's git directory, where git does not look, and renamed into
// place; it is removed on an error or a cancelled ctx, and one left by a
// killed run is removed by the next.
func CloneCargoTarget(ctx context.Context, req CargoTargetRequest) (CargoTargetResult, error) {
	skip := func(format string, a ...any) (CargoTargetResult, error) {
		return CargoTargetResult{Skipped: fmt.Sprintf(format, a...)}, nil
	}

	project := filepath.Join(req.Dest, req.Project)
	if _, err := os.Stat(filepath.Join(project, "Cargo.toml")); err != nil {
		return CargoTargetResult{}, nil
	}
	if !cargoProjectInPlace(req.Dest, req.Project) {
		return skip("its folder in the new worktree is reached through a link")
	}
	tmpRoot, err := cargoTmpRoot(req.Git, req.Dest)
	if err != nil {
		return CargoTargetResult{}, err
	}
	sweepCargoTmp(tmpRoot)

	lock, err := os.ReadFile(filepath.Join(project, "Cargo.lock"))
	if err != nil {
		return skip("no Cargo.lock to match")
	}
	if reason := cargoMovesTarget(project, req.Getenv); reason != "" {
		return skip("%s", reason)
	}
	if _, err := os.Lstat(filepath.Join(project, "target")); !errors.Is(err, os.ErrNotExist) {
		return skip("target/ already exists")
	}
	checkedOut, err := checkoutTime(req.Dest, project)
	if err != nil {
		return CargoTargetResult{}, err
	}

	gitDir := filepath.Dir(tmpRoot)
	if otherVolume(gitDir, project) {
		return skip("the new worktree is on another volume than the repository's git directory")
	}

	sources, others := cargoSources(req, lock)
	if len(sources) == 0 {
		if others > 0 {
			return skip("neither the worktree it was created from nor %s's has a built target/ for this Cargo.lock; hop.add.cloneCargoTargetSiblings uses other worktrees", req.DefaultBranch)
		}
		return skip("no sibling worktree with the same Cargo.lock has a built target/")
	}

	var reason string
	for _, src := range sources {
		rebuild, why, err := cloneFromSource(ctx, req, src, tmpRoot, checkedOut)
		switch {
		case errors.Is(err, syscall.EXDEV) && errors.Is(err, reflink.ErrUnsupported):
			why = "it is on another volume than the repository's git directory"
		case errors.Is(err, reflink.ErrUnsupported):
			why = "the filesystem cannot clone files"
		case err != nil:
			return CargoTargetResult{}, err
		}
		if why == "" {
			return CargoTargetResult{Source: src.path, Rebuild: rebuild}, nil
		}
		// The line names the worktree preferred, not the last tried.
		if reason == "" {
			reason = src.path + ": " + why
		}
	}
	return skip("%s", reason)
}

// checkoutTime is when the worktree dest was checked out: the earlier of
// its .git file and the Cargo.lock of its project. Cargo counts a source unchanged when it is older
// than the last build, so only a build started before this time is sure to
// see dest's own sources as changed.
func checkoutTime(dest, project string) (time.Time, error) {
	var earliest time.Time
	for _, path := range []string{filepath.Join(dest, ".git"), filepath.Join(project, "Cargo.lock")} {
		info, err := os.Lstat(path)
		if err != nil {
			return time.Time{}, err
		}
		if earliest.IsZero() || info.ModTime().Before(earliest) {
			earliest = info.ModTime()
		}
	}
	return earliest, nil
}

// cargoSources are the worktrees Dest could be cloned from, the preferred
// one first, then the default branch's, then (with UseSiblings) the rest,
// the most recently built first. others counts those left out because
// UseSiblings is off.
func cargoSources(req CargoTargetRequest, lock []byte) (sources []cargoSource, others int) {
	seen := map[string]bool{state.ResolvePath(req.Dest): true}
	for _, path := range append([]string{req.Preferred}, req.Siblings...) {
		if path == "" || seen[state.ResolvePath(path)] {
			continue
		}
		seen[state.ResolvePath(path)] = true
		project := filepath.Join(path, req.Project)
		other, err := os.ReadFile(filepath.Join(project, "Cargo.lock"))
		if err != nil || !bytes.Equal(other, lock) {
			continue
		}
		target := filepath.Join(project, "target")
		if info, err := os.Lstat(target); err != nil || !info.IsDir() {
			continue
		}
		tag, err := os.ReadFile(filepath.Join(target, "CACHEDIR.TAG"))
		if err != nil || !strings.HasPrefix(string(tag), cargoCacheTag) {
			continue
		}
		built := lastCargoBuild(target)
		if built.IsZero() {
			continue
		}
		src := cargoSource{
			path:      path,
			preferred: req.Preferred != "" && state.SamePath(path, req.Preferred),
			fallback:  onBranch(req.Git, path, req.DefaultBranch),
			built:     built,
		}
		if !src.preferred && !src.fallback && !req.UseSiblings {
			others++
			continue
		}
		sources = append(sources, src)
	}
	slices.SortStableFunc(sources, func(a, b cargoSource) int {
		rank := func(s cargoSource) int {
			switch {
			case s.preferred:
				return 0
			case s.fallback:
				return 1
			}
			return 2
		}
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return b.built.Compare(a.built)
	})
	return sources, others
}

func onBranch(git StatusRunner, worktree, branch string) bool {
	if branch == "" {
		return false
	}
	head, err := git.RunInDir(worktree, "git", "symbolic-ref", "--short", "-q", "HEAD")
	return err == nil && strings.TrimSpace(head) == branch
}

// cargoDistrust says why the target/ of src must not be run in Dest, or ""
// when nothing speaks against it. A question git cannot answer is answered
// against.
func cargoDistrust(req CargoTargetRequest, src cargoSource) string {
	for _, fork := range req.Forks {
		if state.SamePath(fork, src.path) {
			return "it belongs to a fork"
		}
	}
	if !src.fallback && !req.UseSiblings {
		head, err := req.Git.RunInDir(src.path, "git", "rev-parse", "HEAD")
		if err == nil {
			_, err = req.Git.RunInDir(req.Dest, "git", "merge-base", "--is-ancestor", strings.TrimSpace(head), "HEAD")
		}
		if err != nil {
			return "the new worktree was not created from it"
		}
	}
	if !cargoProjectInPlace(src.path, req.Project) {
		return "its project folder is reached through a link"
	}
	// A target/ that is tracked, or not ignored, may hold files a branch
	// committed rather than files a build here made. icase: on a
	// case-insensitive filesystem Target/ checks out into target/.
	project := filepath.Join(src.path, req.Project)
	tracked, err := req.Git.RunInDir(project, "git", "ls-files", "--", ":(icase)target")
	if err != nil {
		return "git cannot tell whether target/ is tracked there"
	}
	if strings.TrimSpace(tracked) != "" {
		return "target/ holds tracked files there"
	}
	if _, err := req.Git.RunInDir(project, "git", "check-ignore", "-q", "--", "target"); err != nil {
		return "target/ is not git-ignored there"
	}
	return ""
}

// cargoProfileDirs are target and the directories Cargo keeps a lock and
// fingerprints in: target/<profile> and target/<triple>/<profile>.
func cargoProfileDirs(target string) []string {
	dirs := []string{target}
	level := dirs
	for range 2 {
		var next []string
		for _, dir := range level {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				// A linked folder is either one walked here already, or leads
				// out of target, which refuses the source (linkLeavesError).
				if e.IsDir() {
					next = append(next, filepath.Join(dir, e.Name()))
				}
			}
		}
		dirs = append(dirs, next...)
		level = next
	}
	return dirs
}

// lastCargoBuild is when the newest unit in target started compiling (the
// mtime of Cargo's invoked.timestamp files), zero when none did.
func lastCargoBuild(target string) time.Time {
	var last time.Time
	for _, dir := range cargoProfileDirs(target) {
		units := filepath.Join(dir, ".fingerprint")
		entries, err := os.ReadDir(units)
		if err != nil {
			continue
		}
		for _, e := range entries {
			info, err := os.Stat(filepath.Join(units, e.Name(), "invoked.timestamp"))
			if err == nil && info.ModTime().After(last) {
				last = info.ModTime()
			}
		}
	}
	return last
}

// borrowLock is filelock.Borrow; tests replace it.
var borrowLock = filelock.Borrow

// borrowCargoLocks takes every build lock in target shared, so no build
// runs or starts there while it is cloned, and other clones may. Every
// build holds one of them exclusively (Cargo before 1.98 .cargo-lock, since
// then .cargo-build-lock). ok is false when one is held that way.
func borrowCargoLocks(target string) (release func(), ok bool, err error) {
	var releases []func()
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	for _, dir := range cargoProfileDirs(target) {
		// .cargo-lock, and the finer .cargo-*-lock files of newer Cargo.
		locks, err := os.ReadDir(dir)
		if err != nil {
			release()
			return nil, false, err
		}
		for _, e := range locks {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, ".cargo") || !strings.HasSuffix(name, "lock") {
				continue
			}
			r, ok, err := borrowLock(filepath.Join(dir, name))
			if err != nil || !ok {
				release()
				return nil, false, err
			}
			releases = append(releases, r)
		}
	}
	return release, true, nil
}

// cloneFromSource clones Dest's target/ from src, returning the units it
// left out, or why src cannot be used.
func cloneFromSource(ctx context.Context, req CargoTargetRequest, src cargoSource, tmpRoot string, checkedOut time.Time) (rebuild []string, why string, err error) {
	if reason := cargoDistrust(req, src); reason != "" {
		return nil, reason, nil
	}
	project, destProject := filepath.Join(src.path, req.Project), filepath.Join(req.Dest, req.Project)
	if reason := cargoMovesTarget(project, req.Getenv); reason != "" {
		return nil, reason, nil
	}
	same, err := sameCargoSettings(project, destProject)
	if err != nil {
		return nil, "", err
	}
	if !same {
		return nil, "its toolchain file or Cargo config differs", nil
	}

	target, dest := filepath.Join(project, "target"), filepath.Join(destProject, "target")
	// The clone is made beside tmpRoot, and cannot cross a volume.
	if otherVolume(filepath.Dir(tmpRoot), target) {
		return nil, "it is on another volume than the repository's git directory", nil
	}
	release, ok, err := borrowCargoLocks(target)
	// Without locks a running build cannot be seen, so nothing is cloned.
	if errors.Is(err, errors.ErrUnsupported) {
		return nil, "its build locks cannot be checked: the filesystem has no file locks", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "a build is running there", nil
	}
	defer release()
	// Read again under the locks: a build may have finished since.
	if !lastCargoBuild(target).Before(checkedOut) {
		return nil, "built after this worktree was checked out, so Cargo would keep its output for this worktree's sources", nil
	}

	var leaves *linkLeavesError
	if err := outwardLink(target); errors.As(err, &leaves) {
		return nil, leaves.in(req.Project), nil
	} else if err != nil {
		return nil, "", err
	}

	tmp, done, err := newCargoTmp(tmpRoot)
	if err != nil {
		return nil, "", err
	}
	// After the rename below there is nothing left at tmp to remove.
	defer done()
	err = cloneTree(ctx, req.Clone, target, tmp, dest)
	// A build can have made a link since the look above.
	if errors.As(err, &leaves) {
		return nil, leaves.in(req.Project), nil
	}
	if err != nil {
		return nil, "", err
	}
	// A profile or target triple built for the first time has no lock to
	// borrow, so a build can have started in it meanwhile.
	if !lastCargoBuild(tmp).Before(checkedOut) {
		return nil, "a build started there while it was being cloned", nil
	}
	rebuild, err = dropSourceUnits(tmp, src.path, target)
	if err != nil {
		return nil, "", err
	}
	if len(rebuild) > 0 {
		kept, err := hasUnits(tmp)
		if err != nil {
			return nil, "", err
		}
		if !kept {
			return nil, noneReused(src.path, req.Getenv), nil
		}
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return nil, "target/ already exists", nil
	}
	err = os.Rename(tmp, dest)
	if errors.Is(err, syscall.EXDEV) {
		return nil, "the new worktree is on another volume than the repository's git directory", nil
	}
	return rebuild, "", err
}

// resolveExisting is path with every link resolved as far as it exists.
// path is not cleaned first: ".." applies to what a link leads to.
func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	i := strings.LastIndexByte(path, filepath.Separator)
	if i <= 0 {
		return path, nil
	}
	parent, err := resolveExisting(path[:i])
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, path[i+1:]), nil
}

// clonedLink is what the link at rel (below src) becomes in the clone that
// ends up at final: a link to the same place within the clone.
func clonedLink(src, resolvedSrc, rel, final string) (string, error) {
	path := filepath.Join(src, rel)
	link, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	to := link
	if !filepath.IsAbs(link) {
		to = filepath.Dir(path) + string(filepath.Separator) + link
	}
	leaves := func(to string) error {
		return &linkLeavesError{link: filepath.Join(filepath.Base(src), rel), to: to}
	}
	resolved, err := resolveExisting(to)
	if err != nil {
		return "", leaves(link)
	}
	within, err := filepath.Rel(resolvedSrc, resolved)
	if err != nil || !filepath.IsLocal(within) {
		return "", leaves(resolved)
	}
	if filepath.IsAbs(link) {
		return filepath.Join(final, within), nil
	}
	// A relative link that stays inside on the way there is right as is.
	if filepath.IsLocal(filepath.Join(filepath.Dir(rel), link)) {
		return link, nil
	}
	return filepath.Rel(filepath.Dir(rel), within)
}

// cloneTree fills the empty directory tmp with a clone of src. final is
// where tmp is renamed to. Directory modes are applied last, so a
// read-only one can still be filled.
func cloneTree(ctx context.Context, clone func(src, dst string) error, src, tmp, final string) error {
	resolvedSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	type dirMode struct {
		path string
		mode os.FileMode
	}
	var dirs []dirMode
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		to := filepath.Join(tmp, rel)
		switch {
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			dirs = append(dirs, dirMode{to, info.Mode().Perm()})
			if rel == "." {
				return nil
			}
			return os.Mkdir(to, 0o700)
		case d.Type()&os.ModeSymlink != 0:
			link, err := clonedLink(src, resolvedSrc, rel, final)
			if err != nil {
				return err
			}
			return os.Symlink(link, to)
		case d.Type().IsRegular():
			return clone(path, to)
		}
		// Sockets and pipes belong to the process that made them.
		return nil
	})
	if err != nil {
		return err
	}
	for _, dir := range slices.Backward(dirs) {
		if err := os.Chmod(dir.path, dir.mode); err != nil {
			return err
		}
	}
	return nil
}
