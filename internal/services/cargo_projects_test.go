package services_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	gitpkg "hop.top/git/internal/git"
	"hop.top/git/internal/services"
)

func TestCargoProjectDirs(t *testing.T) {
	got := services.CargoProjectDirs([]string{
		"Cargo.lock",
		"sdk/rs/Cargo.lock",
		"rs/Cargo.lock",
		"rs/Cargo.toml",
		"rs/src/Cargo.lock.md",
		"engine/sdk/rs-engine/Cargo.lock",
		"cli/testdata/rust/Cargo.lock",
		"testdata/Cargo.lock",
		"fixtures/scan/Cargo.lock",
		"a/__fixtures__/Cargo.lock",
		"rs/examples/web/Cargo.lock",
		"vendor/serde/Cargo.lock",
		"rs/target/package/app/Cargo.lock",
		"my-examples/Cargo.lock",
	})

	assert.Equal(t, []string{"engine/sdk/rs-engine", "my-examples", "rs", "sdk/rs"}, got)
}

// Only what git tracks counts: the disk is not searched.
func TestTrackedCargoProjects(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	for _, p := range []string{"Cargo.lock", "rs/Cargo.lock", "dir with space/Cargo.lock", "testdata/x/Cargo.lock"} {
		write(t, filepath.Join(dir, p), "v1")
	}
	git(t, dir, "add", "-A")
	write(t, filepath.Join(dir, "untracked", "Cargo.lock"), "v1")

	got, err := services.TrackedCargoProjects(gitpkg.New(), dir)

	require.NoError(t, err)
	assert.Equal(t, []string{"dir with space", "rs"}, got)
}

type projectHub struct {
	*cargoHub
	t *testing.T
}

func newProjectHub(t *testing.T) projectHub {
	return projectHub{newCargoHub(t), t}
}

// worktree is a checkout with a project in each of dirs and none at the
// root.
func (h projectHub) worktree(name string, dirs ...string) string {
	h.t.Helper()
	root := rustWorktree(h.t, h.dir, name, "root")
	require.NoError(h.t, os.Remove(filepath.Join(root, "Cargo.toml")))
	for _, dir := range dirs {
		write(h.t, filepath.Join(root, dir, "Cargo.toml"), "[package]\n")
		write(h.t, filepath.Join(root, dir, "Cargo.lock"), "lock of "+dir)
	}
	return root
}

func (h projectHub) build(root string, dirs ...string) {
	h.t.Helper()
	for _, dir := range dirs {
		built(h.t, filepath.Join(root, dir), h.hourAgo)
	}
}

func (h projectHub) clone(req services.CargoTargetRequest, dirs ...string) map[string]services.CargoProjectResult {
	h.t.Helper()
	m := map[string]services.CargoProjectResult{}
	services.CloneCargoTargets(context.Background(), req, dirs, func(r services.CargoProjectResult) {
		m[r.Project] = r
	})
	return m
}

func TestCargoTargets_EachProjectPicksItsOwnSource(t *testing.T) {
	h := newProjectHub(t)
	dirs := []string{"rs", "sdk/rs", "go/rs"}
	a := h.worktree("a", dirs...)
	b := h.worktree("b", dirs...)
	h.build(a, "rs", "go/rs")
	h.build(b, "rs", "sdk/rs")
	write(t, filepath.Join(a, "rs", "target", "owner"), "a")
	write(t, filepath.Join(b, "rs", "target", "owner"), "b")
	dest := h.worktree("new", dirs...)
	req := h.request(dest, b, a, b, dest)
	req.UseSiblings = true

	res := h.clone(req, dirs...)

	require.Len(t, res, 3, "a root that is no Cargo project says nothing")
	assert.Equal(t, a, res["go/rs"].Source, "only a built go/rs")
	assert.Equal(t, b, res["rs"].Source, "both built rs; b is preferred")
	assert.Equal(t, b, res["sdk/rs"].Source, "only b built sdk/rs")
	owner, err := os.ReadFile(filepath.Join(dest, "rs", "target", "owner"))
	require.NoError(t, err)
	assert.Equal(t, "b", string(owner))
	for _, dir := range dirs {
		assertNoLeftovers(t, filepath.Join(dest, dir))
	}
	assert.NoDirExists(t, filepath.Join(filepath.Dir(h.dir), "bare.git", "git-hop-tmp"))
}

// The root and a nested project are cloned in one run.
func TestCargoTargets_RootAndNested(t *testing.T) {
	h := newProjectHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	write(t, filepath.Join(src, "rs", "Cargo.toml"), "[package]\n")
	write(t, filepath.Join(src, "rs", "Cargo.lock"), "lock of rs")
	h.build(src, "rs")
	dest := rustWorktree(t, h.dir, "new", "v1")
	write(t, filepath.Join(dest, "rs", "Cargo.toml"), "[package]\n")
	write(t, filepath.Join(dest, "rs", "Cargo.lock"), "lock of rs")

	res := h.clone(h.request(dest, src, src), "rs")

	require.Len(t, res, 2)
	assert.Equal(t, src, res[""].Source, res[""].Skipped)
	assert.Equal(t, src, res["rs"].Source, res["rs"].Skipped)
}

func TestCargoTargets_OtherSiblingsAreOptIn(t *testing.T) {
	h := newProjectHub(t)
	main := h.worktree("main", "rs", "sdk/rs")
	other := h.worktree("other", "rs", "sdk/rs")
	h.build(main, "sdk/rs")
	h.build(other, "rs", "sdk/rs")
	dest := h.worktree("new", "rs", "sdk/rs")
	req := h.request(dest, "", main, other)

	res := h.clone(req, "rs", "sdk/rs")

	assert.Empty(t, res["rs"].Source)
	assert.Contains(t, res["rs"].Skipped, "hop.add.cloneCargoTargetSiblings")
	assert.Equal(t, main, res["sdk/rs"].Source, "the default branch's is a source")

	dest = h.worktree("new2", "rs")
	req.Dest, req.UseSiblings = dest, true
	assert.Equal(t, other, h.clone(req, "rs")["rs"].Source)
}

func TestCargoTargets_ForkWorktreeIsNeverASource(t *testing.T) {
	h := newProjectHub(t)
	fork := h.worktree("fork", "rs")
	h.build(fork, "rs")
	dest := h.worktree("new", "rs")
	req := h.request(dest, fork, fork)
	req.UseSiblings = true
	req.Forks = []string{fork}

	res := h.clone(req, "rs")

	assert.Empty(t, res["rs"].Source)
	assert.Contains(t, res["rs"].Skipped, "belongs to a fork")
	assertNoTarget(t, filepath.Join(dest, "rs"))
}

// A unit of a nested project can name a file anywhere in the source
// worktree, not only below the project's folder.
func TestCargoTargets_DropsUnitsNamingTheSourceWorktree(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "rs")
	h.build(src, "rs")
	debug := filepath.Join(src, "rs", "target", "debug")
	write(t, filepath.Join(debug, ".fingerprint", "watches-1", "run-build-script"), "hash")
	write(t, filepath.Join(debug, "build", "watches-1", "output"), "cargo:rerun-if-changed="+src+"/proto/api.proto\n")
	dest := h.worktree("new", "rs")

	res := h.clone(h.request(dest, src, src), "rs")

	require.Equal(t, src, res["rs"].Source, res["rs"].Skipped)
	assert.Equal(t, []string{"watches-1"}, res["rs"].Rebuild)
	assert.NoDirExists(t, filepath.Join(dest, "rs", "target", "debug", "build", "watches-1"))
}

// Every check is made for the project, not for the worktree.
func TestCargoTargets_GuardsApplyPerProject(t *testing.T) {
	h := newProjectHub(t)
	dirs := []string{"busy", "config", "exists", "include", "linkout", "lock", "moved", "ok",
		"stale", "toolchain", "tracked", "unbuilt", "unignored"}
	src := h.worktree("main", dirs...)
	h.build(src, "busy", "config", "exists", "include", "linkout", "lock", "moved", "ok",
		"stale", "toolchain", "tracked", "unignored")
	dest := h.worktree("new", dirs...)
	// Built after the new worktree was checked out.
	stamp := filepath.Join(src, "stale", "target", "debug", ".fingerprint", "dep-1", "invoked.timestamp")
	setMtime(t, stamp, time.Now().Add(time.Hour))

	// As cargo holds it: locked exclusively.
	cargo := filelock.New(filepath.Join(src, "busy", "target", "debug", ".cargo-lock"))
	ok, err := cargo.TryAcquire()
	require.NoError(t, err)
	require.True(t, ok)
	defer cargo.Release()
	write(t, filepath.Join(dest, "config", ".cargo", "config.toml"), "[profile.dev]\ndebug = false\n")
	write(t, filepath.Join(dest, "exists", "target", "mine"), "")
	write(t, filepath.Join(dest, "lock", "Cargo.lock"), "another")
	for _, wt := range []string{src, dest} {
		write(t, filepath.Join(wt, "moved", ".cargo", "config.toml"), "[build]\ntarget-dir = \"../shared\"\n")
		write(t, filepath.Join(wt, "include", ".cargo", "config.toml"), "include = [\"more.toml\"]\n")
	}
	write(t, filepath.Join(src, "toolchain", "rust-toolchain"), "nightly")
	git(t, src, "add", "-f", "tracked/target/CACHEDIR.TAG")
	write(t, filepath.Join(src, "unignored", ".gitignore"), "!target/\n")
	require.NoError(t, os.Symlink("../../Cargo.toml", filepath.Join(src, "linkout", "target", "debug", "manifest")))

	res := h.clone(h.request(dest, "", src), dirs...)

	require.Len(t, res, len(dirs))
	for dir, want := range map[string]string{
		"busy":      "a build is running",
		"config":    "Cargo config differs",
		"exists":    "target/ already exists",
		"include":   "uses include",
		"linkout":   "a link that leads out of it",
		"lock":      "no sibling worktree with the same Cargo.lock",
		"moved":     "sets build.target-dir",
		"stale":     "built after this worktree",
		"toolchain": "Cargo config differs",
		"tracked":   "holds tracked files",
		"unbuilt":   "no sibling worktree with the same Cargo.lock",
		"unignored": "is not git-ignored",
	} {
		assert.Contains(t, res[dir].Skipped, want, dir)
		assert.Empty(t, res[dir].Source, dir)
		if dir != "exists" {
			assertNoTarget(t, filepath.Join(dest, dir))
		}
	}
	assert.Contains(t, res["linkout"].Skipped, "out of it: linkout/target/debug/manifest -> ",
		"the link is named from the worktree root")
	assert.Equal(t, src, res["ok"].Source, res["ok"].Skipped)
}

// Also a link made after target/ was looked over, found while cloning.
func TestCargoTargets_LinkMadeWhileCloningIsNamedFromTheRoot(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "rs")
	h.build(src, "rs")
	dest := h.worktree("new", "rs")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "rs", "target", "release"), 0o755))
	req := h.request(dest, src, src)
	made := false
	req.Clone = func(from, to string) error {
		if !made {
			made = true
			// "release" is walked after "debug", where the first file is.
			require.NoError(t, os.Symlink("../../Cargo.toml", filepath.Join(src, "rs", "target", "release", "late")))
		}
		return copyCloner(from, to)
	}

	res := h.clone(req, "rs")

	assert.Contains(t, res["rs"].Skipped, "out of it: rs/target/release/late -> ")
	assertNoTarget(t, filepath.Join(dest, "rs"))
}

// A project folder that is a link is some other folder, here a fork's.
func TestCargoTargets_SourceFolderReachedThroughALink(t *testing.T) {
	h := newProjectHub(t)
	main := h.worktree("main")
	fork := h.worktree("fork", "sdk/rs")
	h.build(fork, "sdk/rs")
	require.NoError(t, os.Symlink(filepath.Join(fork, "sdk"), filepath.Join(main, "sdk")))
	dest := h.worktree("new", "sdk/rs")
	req := h.request(dest, "", main)
	req.Forks = []string{fork}

	res := h.clone(req, "sdk/rs")

	assert.Contains(t, res["sdk/rs"].Skipped, "reached through a link")
	assertNoTarget(t, filepath.Join(dest, "sdk/rs"))
}

// The clone is made where git does not look, and one a dead run left is
// swept, also when the only project is below the root.
func TestCargoTargets_TemporaryFolderAndSweep(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "rs")
	h.build(src, "rs")
	dest := h.worktree("new", "rs")
	tmp := filepath.Join(filepath.Dir(h.dir), "bare.git", "git-hop-tmp")
	dead := filepath.Join(tmp, "target-1-1")
	write(t, filepath.Join(dead, "f"), "x")
	write(t, dead+".lock", "")
	before := git(t, dest, "status", "--porcelain", "-uall")
	req := h.request(dest, src, src)
	var seen []string
	req.Clone = func(from, to string) error {
		assert.True(t, isBelowDir(to, resolveParent(t, tmp)) || isBelowDir(to, tmp), "cloned into %s", to)
		seen = append(seen, git(t, dest, "status", "--porcelain", "-uall"))
		return copyCloner(from, to)
	}

	res := h.clone(req, "rs")

	require.Equal(t, src, res["rs"].Source, res["rs"].Skipped)
	require.NotEmpty(t, seen)
	for _, status := range seen {
		assert.Equal(t, before, status)
	}
	assert.NoDirExists(t, tmp)
}

// resolveParent is path with its parent's links resolved.
func resolveParent(t *testing.T, path string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	require.NoError(t, err)
	return filepath.Join(parent, filepath.Base(path))
}

// Checked again on the finished clone, in the project's own target/.
func TestCargoTargets_BuildStartedDuringCloneDiscards(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "rs")
	h.build(src, "rs")
	dest := h.worktree("new", "rs")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "rs", "target", "release"), 0o755))
	req := h.request(dest, src, src)
	started := false
	req.Clone = func(from, to string) error {
		if !started {
			started = true
			stamp := filepath.Join(src, "rs", "target", "release", ".fingerprint", "new-1", "invoked.timestamp")
			write(t, stamp, "")
			setMtime(t, stamp, time.Now().Add(time.Second))
		}
		return copyCloner(from, to)
	}

	res := h.clone(req, "rs")

	assert.Contains(t, res["rs"].Skipped, "a build started there while it was being cloned")
	assertNoTarget(t, filepath.Join(dest, "rs"))
}

func TestCargoTargets_LinksIntoTargetFollowTheClone(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "rs")
	h.build(src, "rs")
	debug := filepath.Join(src, "rs", "target", "debug")
	require.NoError(t, os.Symlink(filepath.Join(debug, "deps"), filepath.Join(debug, "abs")))
	dest := h.worktree("new", "rs")

	res := h.clone(h.request(dest, src, src), "rs")

	require.Equal(t, src, res["rs"].Source, res["rs"].Skipped)
	got, err := filepath.EvalSymlinks(filepath.Join(dest, "rs", "target", "debug", "abs"))
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(filepath.Join(dest, "rs", "target", "debug", "deps"))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestCargoTargets_AFailureDoesNotStopTheOthers(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "a", "b")
	h.build(src, "a", "b")
	dest := h.worktree("new", "a", "b")
	req := h.request(dest, "", src)
	req.Clone = func(from, to string) error {
		if strings.Contains(from, filepath.Join("main", "a", "target")) {
			return errors.New("disk trouble")
		}
		return copyCloner(from, to)
	}

	res := h.clone(req, "a", "b")

	assert.ErrorContains(t, res["a"].Err, "disk trouble")
	assertNoTarget(t, filepath.Join(dest, "a"))
	assert.Equal(t, src, res["b"].Source)
}

func TestCargoTargets_InterruptStopsAtOnce(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "a", "b")
	h.build(src, "a", "b")
	dest := h.worktree("new", "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	req := h.request(dest, "", src)
	req.Clone = func(from, to string) error {
		cancel()
		return copyCloner(from, to)
	}

	var res []services.CargoProjectResult
	services.CloneCargoTargets(ctx, req, []string{"a", "b"}, func(r services.CargoProjectResult) { res = append(res, r) })

	assert.Empty(t, res, "nothing is said of the project cut short, nor of one never tried")
	assertNoTarget(t, filepath.Join(dest, "a"))
	assertNoTarget(t, filepath.Join(dest, "b"))
}

// doctor audits the root's target/ only: a release that could link it into
// the store detected Cargo at the root and never linked one below.
func TestDepsCargo_NestedTargetLinkIsNotAudited(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	shared := filepath.Join(services.DepsStorePath(hopspace), "083791", "target")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	dm := newStoreManager(t, hopspace, cargoPM("true"))
	wt := newCargoWorktree(t, filepath.Join(hopspace, "hops", "main"))
	require.NoError(t, os.Symlink(shared, filepath.Join(wt, "target")))
	write(t, filepath.Join(wt, "rs", "Cargo.toml"), "[package]\n")
	write(t, filepath.Join(wt, "rs", "Cargo.lock"), "v1")
	require.NoError(t, os.Symlink(shared, filepath.Join(wt, "rs", "target")))

	issues, err := dm.Audit(map[string]string{"main": wt})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	require.NoError(t, dm.Fix(issues, false))

	_, err = os.Lstat(filepath.Join(wt, "target"))
	assert.True(t, os.IsNotExist(err), "root link removed")
	_, err = os.Readlink(filepath.Join(wt, "rs", "target"))
	assert.NoError(t, err, "the nested one is left as it is")
}

// Each project is reported when it is done, so an interrupt during a later
// one hides nothing that was cloned.
func TestCargoTargets_ReportedAsEachFinishes(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "a", "b", "c")
	h.build(src, "a", "b", "c")
	dest := h.worktree("new", "a", "b", "c")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var reported, atB []string
	req := h.request(dest, "", src)
	req.Clone = func(from, to string) error {
		if strings.Contains(from, filepath.Join("main", "b", "target")) {
			atB = slices.Clone(reported)
			cancel()
		}
		return copyCloner(from, to)
	}

	services.CloneCargoTargets(ctx, req, []string{"a", "b", "c"}, func(r services.CargoProjectResult) {
		reported = append(reported, r.Project)
	})

	assert.Equal(t, []string{"a"}, atB, "a was reported before b was cloned")
	assert.Equal(t, []string{"a"}, reported)
}

// The new worktree's folder reached through a link is some other folder:
// nothing is written through it.
func TestCargoTargets_DestinationFolderReachedThroughALink(t *testing.T) {
	h := newProjectHub(t)
	src := h.worktree("main", "sdk/rs")
	h.build(src, "sdk/rs")
	dest := h.worktree("new")
	outside := filepath.Join(filepath.Dir(h.dir), "outside")
	write(t, filepath.Join(outside, "rs", "Cargo.toml"), "[package]\n")
	write(t, filepath.Join(outside, "rs", "Cargo.lock"), "lock of sdk/rs")
	require.NoError(t, os.Symlink(outside, filepath.Join(dest, "sdk")))

	res := h.clone(h.request(dest, src, src), "sdk/rs")

	assert.Empty(t, res["sdk/rs"].Source)
	assert.Contains(t, res["sdk/rs"].Skipped, "its folder in the new worktree is reached through a link")
	assert.NoDirExists(t, filepath.Join(outside, "rs", "target"))
}

// A member's own lock file, left behind, is not a project.
func TestTrackedCargoProjects_WorkspaceMembersAreNotProjects(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q")
	write(t, filepath.Join(dir, "Cargo.toml"),
		"[workspace]\nmembers = [\"core\", \"./py\", \"crates/*\", \"own\"]\nexclude = [\"crates/apart\"]\n")
	write(t, filepath.Join(dir, "sdk", "Cargo.toml"), "[workspace]\nmembers = [\"rs\"]\n")
	for _, p := range []string{"core", "py", "crates/a", "crates/apart", "other", "sdk/rs", "sdk/loose"} {
		write(t, filepath.Join(dir, p, "Cargo.toml"), "[package]\n")
	}
	write(t, filepath.Join(dir, "own", "Cargo.toml"), "[workspace]\n")
	for _, p := range []string{"core", "py", "crates/a", "crates/apart", "other", "own", "sdk", "sdk/rs", "sdk/loose"} {
		write(t, filepath.Join(dir, p, "Cargo.lock"), "v1")
	}
	git(t, dir, "add", "-A")

	got, err := services.TrackedCargoProjects(gitpkg.New(), dir)

	require.NoError(t, err)
	assert.Equal(t, []string{"crates/apart", "other", "own", "sdk", "sdk/loose"}, got)
}

const cargoTag = cacheTag + "# This file is a cache directory tag created by cargo.\n"

// A Cargo target/ is build output at any depth: the ignored-file copy
// leaves it out, neither read nor counted, and says what it is.
func TestCopyIgnored_LeavesCargoTargets(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry run %v", dryRun), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			cargo := func(dir string) {
				write(t, filepath.Join(src, dir, "CACHEDIR.TAG"), cargoTag)
				write(t, filepath.Join(src, dir, "debug", "app"), strings.Repeat("x", 4096))
			}
			cargo("rs/target")     // an entry of its own, no Cargo.toml left
			cargo("target")        // the root's
			cargo("work/a/target") // inside an ignored folder
			write(t, filepath.Join(src, "work", "a", "notes"), "n")
			// Other tools' target/ folders.
			write(t, filepath.Join(src, "java", "target", "app.jar"), "jar")
			write(t, filepath.Join(src, "java", "Cargo.toml"), "[package]\n")
			write(t, filepath.Join(src, "tagged", "target", "CACHEDIR.TAG"), cacheTag)
			status := fakeStatus("!! rs/target/\x00!! target/\x00!! work/\x00!! java/target/\x00!! tagged/target/\x00")

			res, err := services.CopyIgnored(afero.NewOsFs(), status, src, dst, services.IgnoredCopyOptions{
				MaxBytes: 1024, DepsManaged: map[string]bool{"target": true}, DryRun: dryRun,
			})

			require.NoError(t, err)
			assert.ElementsMatch(t, []services.IgnoredSkip{
				{Path: "rs/target", Reason: services.SkipCargoBuild},
				{Path: "target", Reason: services.SkipCargoBuild},
				{Path: "work/a/target", Reason: services.SkipCargoBuild},
			}, res.Skipped, "nothing is over the limit: target/ is not counted")
			assert.ElementsMatch(t, []string{"java/target", "tagged/target", "work"}, res.Copied)
			assert.Empty(t, res.Warnings)
			if !dryRun {
				assert.FileExists(t, filepath.Join(dst, "work", "a", "notes"))
				assert.NoDirExists(t, filepath.Join(dst, "work", "a", "target"))
				assert.NoDirExists(t, filepath.Join(dst, "rs", "target"))
				assert.FileExists(t, filepath.Join(dst, "java", "target", "app.jar"))
			}
		})
	}
}

// A link named target is the user's own, copied as a link.
func TestCopyIgnored_CopiesALinkNamedTarget(t *testing.T) {
	src, dst, shared := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(shared, "CACHEDIR.TAG"), cargoTag)
	require.NoError(t, os.MkdirAll(filepath.Join(src, "rs"), 0o755))
	require.NoError(t, os.Symlink(shared, filepath.Join(src, "rs", "target")))

	res, err := services.CopyIgnored(afero.NewOsFs(), fakeStatus("!! rs/target\x00"), src, dst, services.IgnoredCopyOptions{})

	require.NoError(t, err)
	assert.Equal(t, []string{"rs/target"}, res.Copied)
}

// A marked path keeps its own reason and names the rule, a Cargo target/
// too, as an entry or inside one that another rule ignores. Nothing below a
// target/ is asked about, and the dry run says what the real run does.
func TestCopyIgnored_MarkedCargoTargetIsMarked(t *testing.T) {
	src := t.TempDir()
	git(t, src, "init", "-q")
	write(t, filepath.Join(src, ".gitignore"), "work/\n#-hop-#\ntarget/\n")
	write(t, filepath.Join(src, "rs", "target", "CACHEDIR.TAG"), cargoTag)
	write(t, filepath.Join(src, "work", "a", "target", "CACHEDIR.TAG"), cargoTag)
	write(t, filepath.Join(src, "work", "a", "target", "debug", "app"), "bin")
	write(t, filepath.Join(src, "work", "a", "notes"), "n")
	write(t, filepath.Join(src, "rs", "lib.rs"), "")
	git(t, src, "add", "rs/lib.rs")

	var results [][]services.IgnoredSkip
	for _, dryRun := range []bool{true, false} {
		asked := &askingGit{Git: gitpkg.New()}
		res, err := services.CopyIgnored(afero.NewOsFs(), asked, src, t.TempDir(), services.IgnoredCopyOptions{DryRun: dryRun})

		require.NoError(t, err)
		assert.ElementsMatch(t, []services.IgnoredSkip{
			{Path: "rs/target", Reason: services.SkipMarked, Rules: []string{".gitignore:3"}},
			{Path: "work/a/target", Reason: services.SkipMarked, Rules: []string{".gitignore:3"}},
		}, res.Skipped)
		assert.Equal(t, []string{"work"}, res.Copied, "the target/ sits inside an entry")
		assert.Contains(t, asked.paths, "work/a/target")
		for _, p := range asked.paths {
			assert.NotContains(t, p, "target/", "nothing below a target/ is asked about")
		}
		results = append(results, res.Skipped)
	}
	assert.Equal(t, results[0], results[1])
}

// askingGit records the paths the marker check is handed.
type askingGit struct {
	*gitpkg.Git
	paths []string
}

func (a *askingGit) MatchRules(ctx context.Context, worktree string, layers [][]gitpkg.RuleFile, paths []gitpkg.RulePath) ([]gitpkg.RuleMatch, error) {
	for _, p := range paths {
		a.paths = append(a.paths, p.Path)
	}
	return a.Git.MatchRules(ctx, worktree, layers, paths)
}

// fakeStatus answers git status with itself and finds no ignore rules.
type fakeStatus string

func (f fakeStatus) IgnoreFiles(context.Context, string) ([]string, error)    { return nil, nil }
func (f fakeStatus) PrecomposesUnicode(context.Context, string) (bool, error) { return false, nil }
func (f fakeStatus) MatchRules(_ context.Context, _ string, _ [][]gitpkg.RuleFile, paths []gitpkg.RulePath) ([]gitpkg.RuleMatch, error) {
	return make([]gitpkg.RuleMatch, len(paths)), nil
}

func (f fakeStatus) RunInDir(_, _ string, args ...string) (string, error) {
	if len(args) > 0 && args[0] == "status" {
		return string(f), nil
	}
	return "", nil
}
