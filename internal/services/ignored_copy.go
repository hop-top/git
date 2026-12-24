// Package services — ignored_copy.go seeds a freshly-created worktree with
// the git-ignored local state that already exists in the worktree it was
// forked from (.env files, editor/tool config, local caches).
//
// The entry list is never hardcoded: git already knows what is ignored, so
// the set is derived from `git status --porcelain --ignored=traditional`.
// Encoding a list of package-manager or tool directories here would
// reintroduce exactly the maintenance burden this feature exists to remove.
package services

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/git"
)

// StatusRunner is the slice of git this file needs. Declaring it here rather
// than taking the full git.GitInterface keeps the dependency honest, and
// lets tests supply a fake without stubbing forty unrelated methods.
// git.GitInterface satisfies it.
type StatusRunner interface {
	RunInDir(dir string, cmd string, args ...string) (string, error)
	MatchRules(ctx context.Context, worktree string, layers [][]git.RuleFile, paths []git.RulePath) ([]git.RuleMatch, error)
	IgnoreFiles(ctx context.Context, dir string) ([]string, error)
	PrecomposesUnicode(ctx context.Context, dir string) (bool, error)
}

// DefaultIgnoredCopyMaxBytes is the per-entry size ceiling. Entries larger
// than this are skipped and reported rather than copied.
//
// 10 MiB sits above the local state this feature targets (.env files, tool
// config, editor settings, small caches — kilobytes each) and below the
// build output it must not propagate. The motivating case is a compiled
// binary committed nowhere but sitting in the worktree root: copying tens
// of megabytes into every new worktree is precisely the cost users do not
// expect from `git hop add`.
const DefaultIgnoredCopyMaxBytes int64 = 10 << 20 // 10 MiB

// IgnoredCopyResult reports what a CopyIgnored run did. Copied and Skipped
// are relative paths as reported by git, so they are stable to print.
type IgnoredCopyResult struct {
	// Copied lists entries successfully materialised in the destination.
	Copied []string
	// Skipped lists entries deliberately left behind, each with a reason.
	Skipped []IgnoredSkip
	// Warnings lists non-fatal problems hit while copying. A populated
	// Warnings never means the overall operation failed: a worktree
	// without some of its ignored files beats a failed create.
	Warnings []string
}

// SkipReason classifies why an ignored entry was not copied.
type SkipReason string

const (
	// SkipTooLarge marks an entry above the configured size ceiling.
	SkipTooLarge SkipReason = "too-large"
	// SkipDepsManaged marks a path owned by the deps layer, which
	// symlinks it to a shared store keyed on lockfile hash. Copying it
	// would duplicate gigabytes on disk and fight those symlinks.
	SkipDepsManaged SkipReason = "deps-managed"
	// SkipExists marks a path already present in the destination. The
	// destination is never overwritten.
	SkipExists SkipReason = "exists"
	// SkipMarked marks a path whose ignore rule carries IgnoredCopyMarker
	// on the comment line above it — the user opted it out of copying.
	SkipMarked SkipReason = "marked"
	// SkipUnverified marks a path left behind because its ignore rule
	// could not be checked for IgnoredCopyMarker.
	SkipUnverified SkipReason = "unverified"
	// SkipExcludedDefault marks a path matched by
	// DefaultIgnoredCopyExcludes.
	SkipExcludedDefault SkipReason = "excluded-default"
	// SkipExcludedConfig marks a path matched by a
	// hop.add.copyIgnoredExclude pattern.
	SkipExcludedConfig SkipReason = "excluded-config"
	// SkipVenv marks a Python virtual environment: it holds absolute
	// paths, so a copy would still point into the source worktree.
	SkipVenv SkipReason = "virtual-environment"
	// SkipCargoBuild marks a Cargo target/: build output of one worktree.
	SkipCargoBuild SkipReason = "cargo-build"
)

// IgnoredSkip is a single skipped entry plus the reason and, for size
// skips, the measured byte count that tripped the ceiling.
type IgnoredSkip struct {
	Path   string
	Reason SkipReason
	Bytes  int64
	// Files is set when Path is a folder that was copied without this many
	// of the files directly in it.
	Files int
	// Rules names the marked patterns behind a SkipMarked, as "file:line".
	Rules []string
}

// Interrupted is returned by CopyIgnored when a signal arrived while the
// ignore rules were being checked. Nothing has been copied then; the
// worktree itself is the caller's to finish.
type Interrupted struct{ Signal os.Signal }

func (i *Interrupted) Error() string { return "interrupted: " + i.Signal.String() }

// IgnoredCopyOptions configures a CopyIgnored run.
type IgnoredCopyOptions struct {
	// MaxBytes is the per-entry ceiling. Zero or negative means
	// DefaultIgnoredCopyMaxBytes.
	MaxBytes int64
	// DepsManaged is the set of destination-relative paths the deps layer
	// owns. Supplied by DepsManagedPaths so the list is asked for, never
	// re-derived here.
	DepsManaged map[string]bool
	// Exclude holds user patterns (hop.add.copyIgnoredExclude) layered on
	// DefaultIgnoredCopyExcludes; see NewIgnoredCopyExcluder.
	Exclude []string
	// DryRun runs every check and fills the result exactly as a real run
	// would, but writes nothing.
	DryRun bool
}

// DepsManagedPaths returns the worktree-relative paths that the deps layer
// manages for the given worktree, as a set suitable for
// IgnoredCopyOptions.DepsManaged.
//
// The set is obtained by asking the deps layer itself — DetectInWorktree
// reports which package managers apply, and each contributes its DepsDir
// (node_modules, vendor, venv, target, vendor/bundle, …). Deriving the
// list any other way would let the two drift: a custom package manager
// configured in managers.json would be symlinked by EnsureDeps but copied
// by this function, producing a real directory where a symlink belongs.
//
// Go's vendor/ is included deliberately, and for a reason distinct from
// the others. deps_manager.go documents that git-hop must NEVER touch a Go
// vendor/: it is committed source of truth materialised by `git checkout`,
// not a regenerable cache. If it is tracked, git never reports it as
// ignored and this function never sees it. If it IS gitignored, the user
// has opted out of committing it and manages it by hand — copying another
// worktree's vendor/ on top would be git-hop mutating a directory it has
// no claim to. Either way, skipping is correct.
func DepsManagedPaths(m *DepsManager, worktreePath string) map[string]bool {
	managed := make(map[string]bool)
	if m == nil {
		return managed
	}
	detected, err := detectAllPackageManagers(m.fs, worktreePath, m.PackageManagers)
	if err != nil {
		// Detection failure means we cannot prove a path is unmanaged.
		// Return empty rather than a partial set; the caller treats an
		// empty set as "nothing known to be managed" and the no-overwrite
		// guard still protects any symlink already in place.
		return managed
	}
	for _, pm := range detected {
		if pm.DepsDir == "" {
			continue
		}
		managed[filepath.ToSlash(filepath.Clean(pm.DepsDir))] = true
	}
	return managed
}

// ListIgnoredEntries returns the ignored-but-present entries of the
// worktree at path, as worktree-relative paths with any trailing slash
// stripped.
//
// It uses `--ignored=traditional` rather than `--ignored=matching`. The two
// differ on a directory whose every entry is ignored but whose own name
// matches no ignore pattern: `matching` recurses and enumerates each file
// inside, `traditional` collapses it to the single directory entry. That
// distinction decides both cost and correctness here:
//
//   - Cost: a cache directory with 50k files yields 50k lines under
//     `matching` and one under `traditional`. `git hop add` must not pay a
//     per-file price to enumerate directories it is about to copy wholesale.
//   - Correctness: the size guard and the deps-managed guard both apply to
//     a directory as a unit. Given per-file entries, a 24 MiB cache arrives
//     as thousands of individually-under-threshold files and slips past the
//     ceiling entirely, and a deps-managed node_modules/ arrives as
//     node_modules/x/y.js paths that no longer prefix-match the managed
//     name. Collapsed directory entries keep both guards decidable.
//
// -unormal (git's default) is passed explicitly: -uall would force the
// per-file expansion that traditional exists to avoid.
func ListIgnoredEntries(g StatusRunner, worktreePath string) ([]string, error) {
	// -z: without it git quotes names holding spaces or non-ASCII bytes.
	out, err := g.RunInDir(worktreePath, "git", "status", "--porcelain", "-z",
		"--ignored=traditional", "-unormal")
	if err != nil {
		return nil, fmt.Errorf("failed to list ignored entries: %w", err)
	}

	var entries []string
	for _, field := range strings.Split(out, "\x00") {
		// Porcelain v1 ignored records are exactly `!! <path>`. Anything
		// else is a tracked/untracked status record and not ours.
		p, ignored := strings.CutPrefix(field, "!! ")
		if !ignored || p == "" {
			continue
		}
		p = strings.TrimSuffix(p, "/")
		// Defence against a path escaping the worktree. git never emits
		// one, but this list drives filesystem writes into a new worktree.
		// Nor is what a cut-off copy left one of the user's.
		if isStage(p) || filepath.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		entries = append(entries, p)
	}
	sort.Strings(entries)
	return entries, nil
}

// CopyIgnored copies the ignored-but-present entries of srcWorktree into
// dstWorktree, honouring the size ceiling, the deps-managed skip list, the
// IgnoredCopyMarker opt-out, and a strict no-overwrite rule.
//
// It never returns an error for a per-entry failure: those land in
// Warnings and the run continues. A non-nil error means the entry list
// itself could not be obtained, which the caller likewise treats as
// non-fatal.
func CopyIgnored(fs afero.Fs, g StatusRunner, srcWorktree, dstWorktree string, opts IgnoredCopyOptions) (*IgnoredCopyResult, error) {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultIgnoredCopyMaxBytes
	}

	res := &IgnoredCopyResult{}

	entries, err := ListIgnoredEntries(g, srcWorktree)
	if err != nil {
		return res, err
	}

	excluder := NewIgnoredCopyExcluder(opts.Exclude)
	var candidates []string
	for _, rel := range entries {
		if m, builtin := excluder.Match(filepath.ToSlash(rel)); m {
			reason := SkipExcludedConfig
			if builtin {
				reason = SkipExcludedDefault
			}
			res.Skipped = append(res.Skipped, IgnoredSkip{Path: rel, Reason: reason})
			continue
		}
		candidates = append(candidates, rel)
	}
	entries = candidates

	// Plan every entry, then ask about all of them at once, then copy.
	scan := &treeScan{fs: fs, root: srcWorktree, excluder: excluder}
	var plans []*entryPlan
	for _, rel := range entries {
		plan := planIgnoredEntry(scan, dstWorktree, rel, maxBytes, opts.DepsManaged)
		plans = append(plans, plan)
	}

	verdicts, sig, verdictErr := checkMarks(fs, g, srcWorktree, entries, scan, plans)
	if sig != nil {
		return res, &Interrupted{Signal: sig}
	}

	var placer *entryPlacer
	if !opts.DryRun {
		placer = &entryPlacer{fs: fs, dst: dstWorktree}
		defer placer.done()
	}
	for _, p := range plans {
		// The marker is the reason given over any other.
		if v := verdicts[p.rel]; v.reason == SkipMarked {
			res.Skipped = append(res.Skipped, v.skip(p.rel))
			continue
		}
		if p.skip != nil {
			res.Skipped = append(res.Skipped, *p.skip)
			continue
		}
		if p.node == nil {
			res.Warnings = append(res.Warnings, p.warning)
			continue
		}
		node, left := p.node.prune(verdicts)
		res.Skipped = append(res.Skipped, left...)
		if node == nil {
			continue
		}
		for _, venv := range p.venvs {
			res.Skipped = append(res.Skipped, IgnoredSkip{Path: venv, Reason: SkipVenv})
		}
		for _, dir := range p.cargo {
			skip := IgnoredSkip{Path: dir, Reason: SkipCargoBuild}
			if v := verdicts[dir]; v.reason == SkipMarked {
				skip = v.skip(dir)
			}
			res.Skipped = append(res.Skipped, skip)
		}
		if opts.DryRun {
			res.Copied = append(res.Copied, p.rel)
			continue
		}
		if err := fs.MkdirAll(filepath.Dir(filepath.Join(dstWorktree, p.rel)), 0o755); err != nil {
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("could not create parent for %s: %v", p.rel, err))
			continue
		}
		if err := placer.place(node, srcWorktree); err != nil {
			res.Warnings = append(res.Warnings,
				fmt.Sprintf("could not copy %s: %v", p.rel, err))
			continue
		}
		res.Copied = append(res.Copied, p.rel)
	}

	if warning := unverifiedWarning(res.Skipped, verdictErr, srcWorktree); warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	return res, nil
}

// entryPlan is what is to happen to one ignored entry, marker aside: it is
// skipped, or node is copied, or warning says why neither.
type entryPlan struct {
	rel     string
	skip    *IgnoredSkip
	node    *copyNode
	isDir   bool
	venvs   []string // virtual environments inside node, left out
	cargo   []string // Cargo target/ folders inside node, left out
	warning string
}

func planIgnoredEntry(scan *treeScan, dstWorktree, rel string, maxBytes int64, depsManaged map[string]bool) *entryPlan {
	fs, plan := scan.fs, &entryPlan{rel: rel}
	srcPath := filepath.Join(scan.root, rel)
	info, statErr := lstat(fs, srcPath)
	plan.isDir = statErr == nil && info.IsDir()
	skip := func(reason SkipReason, bytes int64) *entryPlan {
		plan.skip = &IgnoredSkip{Path: rel, Reason: reason, Bytes: bytes}
		return plan
	}
	warn := func(what string, err error) *entryPlan {
		plan.warning = fmt.Sprintf("could not %s: %v", what, err)
		return plan
	}

	// Told before the deps layer's answer, which knows the root's by name
	// alone, and before anything of it is sized or read.
	if isCargoBuild(fs, filepath.Join(scan.root, rel)) {
		return skip(SkipCargoBuild, 0)
	}
	if depsManaged[filepath.ToSlash(rel)] {
		return skip(SkipDepsManaged, 0)
	}
	// Never overwrite. LstatIfPossible is used so an existing symlink in the
	// destination (a deps-layer symlink already materialised) counts as
	// present rather than being followed to a missing target.
	if exists, err := lexists(fs, filepath.Join(dstWorktree, rel)); err != nil {
		return warn("check "+rel+" in destination", err)
	} else if exists {
		return skip(SkipExists, 0)
	}

	if statErr != nil {
		// Raced away between the status call and now, or unreadable.
		return warn("stat "+rel, statErr)
	}
	// A symlink is copied as a symlink — never followed. Following would
	// risk pulling in an unbounded tree (or a cycle) through a link that
	// points at a parent directory.
	if info.Mode()&os.ModeSymlink == 0 {
		if info.IsDir() && isVenv(fs, srcPath) {
			return skip(SkipVenv, 0)
		}
		size, err := entrySize(fs, srcPath, info, maxBytes)
		if err != nil {
			return warn("size "+rel, err)
		}
		if size > maxBytes {
			return skip(SkipTooLarge, size)
		}
	}

	venvs, cargo := len(scan.venvs), len(scan.cargo)
	plan.node = scan.read(rel, info)
	plan.venvs, plan.cargo = scan.venvs[venvs:], scan.cargo[cargo:]
	return plan
}

// entrySize returns the byte size of a file, or the recursive size of a
// directory. Directory walking stops early once the running total passes
// limit: the caller only needs to know whether the ceiling was crossed, and
// a multi-gigabyte cache should not be fully traversed to learn that.
// Symlinks encountered inside contribute nothing and are not followed.
func entrySize(fs afero.Fs, path string, info os.FileInfo, limit int64) (int64, error) {
	if !info.IsDir() {
		return info.Size(), nil
	}
	var total int64
	errStop := fmt.Errorf("size limit exceeded")
	err := afero.Walk(fs, path, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			// An unreadable child should not abort the whole measurement;
			// it simply contributes nothing.
			return nil
		}
		if fi.IsDir() && isCargoBuild(fs, p) {
			// Not copied, so not counted.
			return filepath.SkipDir
		}
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		total += fi.Size()
		if total > limit {
			return errStop
		}
		return nil
	})
	if err != nil && err.Error() != errStop.Error() {
		return total, err
	}
	return total, nil
}

// copyIgnoredFile copies a single regular file preserving its permission
// bits.
//
// The explicit Chmod after the write is load-bearing: afero.WriteFile
// honours mode only when it creates the file, so a write over an existing
// path silently keeps the old mode and drops the exec bit. internal/hop
// backup.go carries the same fix for the same reason — restoring a backup
// over an existing tree stripped the exec bit off every .sh script.
func copyIgnoredFile(fs afero.Fs, src, dst string, perm os.FileMode) error {
	data, err := afero.ReadFile(fs, src)
	if err != nil {
		return err
	}
	if err := afero.WriteFile(fs, dst, data, perm); err != nil {
		return err
	}
	return fs.Chmod(dst, perm)
}

// copySymlink reproduces src's link target at dst without following it.
// On a filesystem without symlink support (afero.MemMapFs) this is a no-op
// rather than an error, so tree copies on such backends still succeed.
func copySymlink(fs afero.Fs, src, dst string) error {
	linker, ok := fs.(afero.Symlinker)
	if !ok {
		return nil
	}
	target, err := linker.ReadlinkIfPossible(src)
	if err != nil {
		return err
	}
	return linker.SymlinkIfPossible(target, dst)
}

// lstat stats path without following a final symlink, falling back to a
// following Stat on filesystems that cannot lstat.
func lstat(fs afero.Fs, path string) (os.FileInfo, error) {
	if lstater, ok := fs.(afero.Lstater); ok {
		info, done, err := lstater.LstatIfPossible(path)
		if done || err == nil {
			return info, err
		}
	}
	return fs.Stat(path)
}

// lexists reports whether path exists, treating a dangling symlink as
// existing (it occupies the name, so writing there would overwrite it).
func lexists(fs afero.Fs, path string) (bool, error) {
	if _, err := lstat(fs, path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
