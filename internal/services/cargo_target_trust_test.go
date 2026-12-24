package services_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	gitpkg "hop.top/git/internal/git"
	"hop.top/git/internal/reflink"
	"hop.top/git/internal/services"
)

// Build output runs in whatever worktree receives it, so by default it
// comes only from the worktree the new one was created from, or the
// default branch's.
func TestCargoTarget_OtherSiblingsAreOptIn(t *testing.T) {
	h := newCargoHub(t)
	main := rustWorktree(t, h.dir, "main", "v1") // nothing built
	other := built(t, rustWorktree(t, h.dir, "other", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, "", main, other)

	res := cloneTarget(t, req)

	assert.Empty(t, res.Source)
	assert.Contains(t, res.Skipped, "hop.add.cloneCargoTargetSiblings")
	assertNoTarget(t, dest)

	req.UseSiblings = true
	assert.Equal(t, other, cloneTarget(t, req).Source)
}

func TestCargoTarget_DefaultBranchWorktreeIsASource(t *testing.T) {
	h := newCargoHub(t)
	main := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")

	assert.Equal(t, main, cloneTarget(t, h.request(dest, "", main)).Source)
}

// The worktree add ran in is not where the new one came from when the new
// branch does not hold its commit: an existing branch checked out as-is.
func TestCargoTarget_NotCreatedFrom(t *testing.T) {
	h := newCargoHub(t)
	review := built(t, rustWorktree(t, h.dir, "review", "v1"), h.hourAgo)
	git(t, review, "commit", "--allow-empty", "-qm", "someone else's work")
	dest := rustWorktree(t, h.dir, "feat", "v1")

	res := cloneTarget(t, h.request(dest, review, review))

	assert.Empty(t, res.Source)
	assert.Contains(t, res.Skipped, "the new worktree was not created from it")
	assertNoTarget(t, dest)
}

func TestCargoTarget_ForkWorktreeIsNeverASource(t *testing.T) {
	h := newCargoHub(t)
	fork := built(t, rustWorktree(t, h.dir, "fork", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, fork, fork)
	req.UseSiblings = true
	req.Forks = []string{fork}

	res := cloneTarget(t, req)

	assert.Empty(t, res.Source)
	assert.Contains(t, res.Skipped, "belongs to a fork")
	assertNoTarget(t, dest)
}

// failingGit fails one git command and runs the rest.
type failingGit struct {
	services.StatusRunner
	on string
}

func (f failingGit) RunInDir(dir, cmd string, args ...string) (string, error) {
	if args[0] == f.on {
		return "", errors.New("git failed")
	}
	return f.StatusRunner.RunInDir(dir, cmd, args...)
}

// What git cannot answer is answered no.
func TestCargoTarget_GitFailureRefuses(t *testing.T) {
	for _, command := range []string{"ls-files", "check-ignore", "merge-base"} {
		t.Run(command, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "src", "v1"), h.hourAgo)
			dest := rustWorktree(t, h.dir, "feat", "v1")
			req := h.request(dest, src, src)
			req.Git = failingGit{gitpkg.New(), command}

			res := cloneTarget(t, req)

			assert.Empty(t, res.Source)
			assert.NotEmpty(t, res.Skipped)
			assertNoTarget(t, dest)
		})
	}
}

// git must never see the clone while it is being made, so a run that dies
// leaves nothing for git add -A.
func TestCargoTarget_CloneIsMadeOutOfGitsSight(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	git(t, dest, "rm", "-q", ".gitignore")
	git(t, dest, "commit", "-qm", "nothing ignored")
	req := h.request(dest, src, src)
	var seen []string
	req.Clone = func(from, to string) error {
		seen = append(seen, git(t, dest, "status", "--porcelain", "-uall"))
		return copyCloner(from, to)
	}

	res := cloneTarget(t, req)

	require.Equal(t, src, res.Source, res.Skipped)
	require.NotEmpty(t, seen)
	for _, status := range seen {
		assert.Equal(t, "?? Cargo.lock", status)
	}
}

func TestCargoTarget_SweepsDeadRunsOnly(t *testing.T) {
	h := newCargoHub(t)
	tmp := filepath.Join(filepath.Dir(h.dir), "bare.git", "git-hop-tmp")
	dead := filepath.Join(tmp, "target-1-1")
	ro := filepath.Join(dead, "debug", "build", "ro")
	write(t, filepath.Join(ro, "f"), "x")
	require.NoError(t, os.Chmod(ro, 0o555))
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	write(t, dead+".lock", "")
	live := filepath.Join(tmp, "target-2-2")
	write(t, filepath.Join(live, "f"), "x")
	running := filelock.New(live + ".lock")
	ok, err := running.TryAcquire()
	require.NoError(t, err)
	require.True(t, ok)
	defer running.Release()
	dest := rustWorktree(t, h.dir, "feat", "v1")

	cloneTarget(t, h.request(dest, ""))

	assert.NoDirExists(t, dead)
	assert.NoFileExists(t, dead+".lock")
	assert.FileExists(t, filepath.Join(live, "f"), "a running clone is left alone")
}

func TestCargoTarget_LeavesNoTemporaryBehind(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)

	cloneTarget(t, h.request(rustWorktree(t, h.dir, "feat", "v1"), src, src))

	assert.NoDirExists(t, filepath.Join(filepath.Dir(h.dir), "bare.git", "git-hop-tmp"))
}

// The refusal names the link and where it leads, and comes before any file
// is cloned.
func TestCargoTarget_LinkLeadingOutSkips(t *testing.T) {
	// arrange returns the link, below the source worktree, and where it leads.
	for name, arrange := range map[string]func(t *testing.T, h *cargoHub, src string) (string, string){
		"profile folder elsewhere": func(t *testing.T, h *cargoHub, src string) (string, string) {
			elsewhere := filepath.Join(h.dir, "elsewhere")
			write(t, filepath.Join(elsewhere, "app"), "x")
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(src, "target", "release")))
			return "target/release", resolved(t, elsewhere)
		},
		"dangling relative link": func(t *testing.T, _ *cargoHub, src string) (string, string) {
			require.NoError(t, os.Symlink("../../gone", filepath.Join(src, "target", "debug", "out")))
			return "target/debug/out", filepath.Join(resolved(t, src), "gone")
		},
		"into the worktree, outside target": func(t *testing.T, _ *cargoHub, src string) (string, string) {
			require.NoError(t, os.Symlink("../../Cargo.toml", filepath.Join(src, "target", "debug", "manifest")))
			return "target/debug/manifest", filepath.Join(resolved(t, src), "Cargo.toml")
		},
		"two links, one named": func(t *testing.T, h *cargoHub, src string) (string, string) {
			elsewhere := filepath.Join(h.dir, "elsewhere")
			write(t, elsewhere, "x")
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(src, "target", "debug", "one")))
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(src, "target", "debug", "two")))
			return "target/debug/one", resolved(t, elsewhere)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
			link, to := arrange(t, h, src)
			dest := rustWorktree(t, h.dir, "feat", "v1")
			req := h.request(dest, src, src)
			cloned := 0
			req.Clone = func(from, into string) error {
				cloned++
				return copyCloner(from, into)
			}

			res := cloneTarget(t, req)

			assert.Empty(t, res.Source)
			assert.Equal(t, src+": its target/ has a link that leads out of it: "+
				filepath.FromSlash(link)+" -> "+to, res.Skipped)
			assert.Zero(t, cloned, "files cloned before the refusal")
			assertNoTarget(t, dest)
		})
	}
}

func resolved(t *testing.T, path string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return got
}

// A clone with every unit left out would reuse nothing.
func TestCargoTarget_NoUnitLeftSkips(t *testing.T) {
	for name, tc := range map[string]struct {
		cargoHome func(h *cargoHub, src string) string
		reason    string
	}{
		"cargo home elsewhere": {
			cargoHome: func(h *cargoHub, _ string) string { return h.cargoHome },
			reason:    "every unit built there recorded paths of that worktree, so none could be reused",
		},
		"cargo home in the source": {
			cargoHome: func(_ *cargoHub, src string) string { return filepath.Join(src, ".cargo-home") },
			reason: "every unit built there recorded paths of that worktree, so none could be reused" +
				" (CARGO_HOME is inside it)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
			h.cargoHome = tc.cargoHome(h, src)
			write(t, filepath.Join(src, "target", "debug", ".fingerprint", "dep-1", "dep-lib-dep"),
				"\x00"+src+"/table.txt\x00")
			dest := rustWorktree(t, h.dir, "feat", "v1")

			res := cloneTarget(t, h.request(dest, src, src))

			assert.Empty(t, res.Source)
			assert.Empty(t, res.Rebuild)
			assert.Equal(t, src+": "+tc.reason, res.Skipped)
			assertNoTarget(t, dest)
		})
	}
}

// A link back into the source's target/ through any spelling of it must
// lead into the clone.
func TestCargoTarget_LinksIntoTargetFollowTheClone(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	debug := filepath.Join(src, "target", "debug")
	alias := filepath.Join(filepath.Dir(h.dir), "alias")
	require.NoError(t, os.Symlink(h.dir, alias))
	require.NoError(t, os.Symlink(filepath.Join(alias, "main", "target", "debug", "deps"), filepath.Join(debug, "aliased")))
	require.NoError(t, os.Symlink("../../../main/target/debug/deps", filepath.Join(debug, "roundabout")))
	require.NoError(t, os.Symlink("../debug/deps", filepath.Join(debug, "local")))
	dest := rustWorktree(t, h.dir, "feat", "v1")

	res := cloneTarget(t, h.request(dest, src, src))

	require.Equal(t, src, res.Source, res.Skipped)
	want, err := filepath.EvalSymlinks(filepath.Join(dest, "target", "debug", "deps"))
	require.NoError(t, err)
	for _, name := range []string{"aliased", "roundabout", "local"} {
		got, err := filepath.EvalSymlinks(filepath.Join(dest, "target", "debug", name))
		require.NoError(t, err, name)
		assert.Equal(t, want, got, name)
	}
}

// A profile nobody had built has no lock to hold, so a build can start in
// it during the clone. Its output is newer than the new worktree.
func TestCargoTarget_BuildStartedDuringCloneDiscards(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "target", "release"), 0o755))
	req := h.request(dest, src, src)
	started := false
	req.Clone = func(from, to string) error {
		if !started {
			started = true
			// "release" sorts after "debug", where the first file is.
			stamp := filepath.Join(src, "target", "release", ".fingerprint", "new-1", "invoked.timestamp")
			write(t, stamp, "")
			setMtime(t, stamp, time.Now().Add(time.Second))
		}
		return copyCloner(from, to)
	}

	res := cloneTarget(t, req)

	assert.Empty(t, res.Source)
	assert.Contains(t, res.Skipped, "a build started there while it was being cloned")
	assertNoTarget(t, dest)
}

// A unit whose record names a file of the source worktree would be fresh
// while that file is unchanged, and keep the source's output.
func TestCargoTarget_DropsUnitsNamingTheSource(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	debug := filepath.Join(src, "target", "debug")
	unit := func(name, record string) {
		write(t, filepath.Join(debug, ".fingerprint", name, "run-build-script"), "hash")
		write(t, filepath.Join(debug, "build", name, "output"), record)
	}
	unit("watches-1", "cargo:rerun-if-changed="+src+"/config.txt\n")
	unit("root-2", "cargo::rustc-env=ROOT="+src+"\n")
	unit("own-3", "cargo:rerun-if-changed="+debug+"/build/own-3/out/gen\n")
	unit("neighbour-4", "cargo:rerun-if-changed="+src+"-other/config.txt\n")
	unit("relative-5", "cargo:rerun-if-changed=build.rs\n")
	// Out of target/ again by "..".
	unit("escapes-7", "cargo:rerun-if-changed="+src+"/target/../shared.txt\n")
	unit("inside-8", "cargo:rerun-if-changed="+debug+"/build/../deps/x\n")
	write(t, filepath.Join(debug, ".fingerprint", "includes-6", "dep-lib-includes"), "\x01\x00"+src+"/table.txt\x00")
	write(t, filepath.Join(src, "target", "release", ".fingerprint", "watches-1", "run-build-script"), "hash")
	write(t, filepath.Join(src, "target", "release", "build", "watches-1", "output"), "cargo:rerun-if-changed="+src+"/a\n")
	dest := rustWorktree(t, h.dir, "feat", "v1")

	res := cloneTarget(t, h.request(dest, src, src))

	require.Equal(t, src, res.Source, res.Skipped)
	assert.Equal(t, []string{"escapes-7", "includes-6", "root-2", "watches-1"}, res.Rebuild)
	clone := filepath.Join(dest, "target", "debug")
	for _, gone := range []string{"watches-1", "root-2", "includes-6", "escapes-7"} {
		assert.NoDirExists(t, filepath.Join(clone, ".fingerprint", gone))
		assert.NoDirExists(t, filepath.Join(clone, "build", gone))
	}
	for _, kept := range []string{"own-3", "neighbour-4", "relative-5", "inside-8"} {
		assert.DirExists(t, filepath.Join(clone, ".fingerprint", kept))
		assert.FileExists(t, filepath.Join(clone, "build", kept, "output"))
	}
	assert.NoDirExists(t, filepath.Join(dest, "target", "release", "build", "watches-1"))
	assert.DirExists(t, filepath.Join(debug, "build", "watches-1"), "the source keeps its units")
}

// One sibling on another volume says nothing about the next.
func TestCargoTarget_NextCandidateWhenOneCannotBeCloned(t *testing.T) {
	h := newCargoHub(t)
	far := built(t, rustWorktree(t, h.dir, "far", "v1"), h.hourAgo)
	near := built(t, rustWorktree(t, h.dir, "near", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, far, far, near)
	req.UseSiblings = true
	req.Clone = func(from, to string) error {
		if isBelowDir(from, filepath.Join(far, "target")) {
			return fmt.Errorf("%w: elsewhere", reflink.ErrUnsupported)
		}
		return copyCloner(from, to)
	}

	res, err := services.CloneCargoTarget(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, near, res.Source, res.Skipped)
}

func isBelowDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// A project below the worktree root is cloned by naming its folder.
func TestCargoTarget_ProjectFolder(t *testing.T) {
	h := newCargoHub(t)
	nested := func(wt string) string {
		write(t, filepath.Join(wt, "rs", "Cargo.toml"), "[package]\n")
		write(t, filepath.Join(wt, "rs", "Cargo.lock"), "v1")
		return wt
	}
	src := nested(rustWorktree(t, h.dir, "main", "v1"))
	built(t, filepath.Join(src, "rs"), h.hourAgo)
	dest := nested(rustWorktree(t, h.dir, "feat", "v1"))
	req := h.request(dest, src, src)
	req.Project = "rs"

	res := cloneTarget(t, req)

	require.Equal(t, src, res.Source, res.Skipped)
	assert.FileExists(t, filepath.Join(dest, "rs", "target", "CACHEDIR.TAG"))
	assert.NoDirExists(t, filepath.Join(dest, "target"))
}

// Several adds at the same moment clone from one source. None of them is a
// build, so none keeps another out.
func TestCargoTarget_ConcurrentClonesShareTheSource(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	first := rustWorktree(t, h.dir, "one", "v1")
	second := rustWorktree(t, h.dir, "two", "v1")
	req := h.request(first, src, src)
	var during *services.CargoTargetResult
	req.Clone = func(from, to string) error {
		if during == nil {
			during = &services.CargoTargetResult{}
			*during = cloneTarget(t, h.request(second, src, src))
		}
		return copyCloner(from, to)
	}

	res := cloneTarget(t, req)

	assert.Equal(t, src, res.Source, res.Skipped)
	require.NotNil(t, during)
	assert.Equal(t, src, during.Source, during.Skipped)
	assert.Equal(t, "from main", clonedFrom(t, first))
	assert.Equal(t, "from main", clonedFrom(t, second))
	assert.False(t, filelock.Held(filepath.Join(src, "target", "debug", ".cargo-lock")))
}

// A clone onto another volume fails at its first file, or, made on the git
// directory's volume, only at the rename: both are asked before cloning.
func TestCargoTarget_OtherVolumeSkipsBeforeCloning(t *testing.T) {
	for name, tc := range map[string]struct {
		away string // the worktree on another volume
		want string
	}{
		"new worktree": {"feat", "the new worktree is on another volume than the repository's git directory"},
		"source":       {"main", "it is on another volume than the repository's git directory"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
			dest := rustWorktree(t, h.dir, "feat", "v1")
			away := filepath.Join(h.dir, tc.away)
			defer services.SetCargoDeviceForTest(func(path string) (uint64, bool) {
				if path == away || isBelowDir(path, away) {
					return 2, true
				}
				return 1, true
			})()
			req := h.request(dest, src, src)
			req.Clone = func(from, to string) error {
				t.Errorf("cloned %s", from)
				return copyCloner(from, to)
			}

			res := cloneTarget(t, req)

			assert.Empty(t, res.Source)
			assert.Contains(t, res.Skipped, tc.want)
			assertNoTarget(t, dest)
		})
	}
}
