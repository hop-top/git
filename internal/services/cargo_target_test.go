package services_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	gitpkg "hop.top/git/internal/git"
	"hop.top/git/internal/reflink"
	"hop.top/git/internal/services"
)

const cacheTag = "Signature: 8a477f597d28d172789f06886806bc55\n# cargo\n"

// copyCloner stands in for the filesystem's clone, so the selection and
// tree walk are tested where no filesystem clones.
func copyCloner(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chmod(dst, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func write(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func setMtime(t *testing.T, path string, at time.Time) {
	t.Helper()
	require.NoError(t, os.Chtimes(path, at, at))
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newBareRepo is a bare repository whose main ignores target/.
func newBareRepo(t *testing.T, dir string) {
	t.Helper()
	seed := filepath.Join(dir, "seed")
	write(t, filepath.Join(seed, ".gitignore"), "target/\n")
	write(t, filepath.Join(seed, "Cargo.toml"), "[package]\n")
	git(t, seed, "init", "-q", "-b", "main")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-qm", "seed")
	git(t, dir, "clone", "-q", "--bare", seed, filepath.Join(dir, "bare.git"))
}

// rustWorktree is a checked-out Rust worktree, without a build: main on
// the branch main, any other on a new branch of its own name from main.
func rustWorktree(t *testing.T, hub, name, lock string) string {
	t.Helper()
	bare := filepath.Join(filepath.Dir(hub), "bare.git")
	wt := filepath.Join(hub, name)
	if name == "main" {
		git(t, bare, "worktree", "add", "-q", wt, "main")
	} else {
		git(t, bare, "worktree", "add", "-q", "-b", name, wt, "main")
	}
	write(t, filepath.Join(wt, "Cargo.lock"), lock)
	return wt
}

// built gives wt a target/ whose last build started at when.
func built(t *testing.T, wt string, when time.Time) string {
	t.Helper()
	write(t, filepath.Join(wt, "target", "CACHEDIR.TAG"), cacheTag)
	write(t, filepath.Join(wt, "target", "debug", ".cargo-lock"), "")
	stamp := filepath.Join(wt, "target", "debug", ".fingerprint", "dep-1", "invoked.timestamp")
	write(t, stamp, "")
	setMtime(t, stamp, when)
	rlib := filepath.Join(wt, "target", "debug", "deps", "libdep.rlib")
	write(t, rlib, "from "+filepath.Base(wt))
	setMtime(t, rlib, when)
	return wt
}

type cargoHub struct {
	dir, cargoHome string
	env            map[string]string
	hourAgo        time.Time
}

func newCargoHub(t *testing.T) *cargoHub {
	t.Helper()
	dir := t.TempDir()
	newBareRepo(t, dir)
	return &cargoHub{
		dir:       filepath.Join(dir, "hub"),
		cargoHome: filepath.Join(dir, "cargo-home"),
		env:       map[string]string{},
		hourAgo:   time.Now().Add(-time.Hour),
	}
}

func (h *cargoHub) request(dest, preferred string, siblings ...string) services.CargoTargetRequest {
	return services.CargoTargetRequest{
		Dest:          dest,
		Preferred:     preferred,
		DefaultBranch: "main",
		Siblings:      siblings,
		Git:           gitpkg.New(),
		Clone:         copyCloner,
		Getenv: func(k string) string {
			if k == "CARGO_HOME" {
				return h.cargoHome
			}
			return h.env[k]
		},
	}
}

func cloneTarget(t *testing.T, req services.CargoTargetRequest) services.CargoTargetResult {
	t.Helper()
	res, err := services.CloneCargoTarget(context.Background(), req)
	require.NoError(t, err)
	return res
}

func assertNoLeftovers(t *testing.T, wt string) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(wt, "target.*"))
	require.NoError(t, err)
	assert.Empty(t, left, "temporary clone left behind")
}

func assertNoTarget(t *testing.T, wt string) {
	t.Helper()
	assert.NoDirExists(t, filepath.Join(wt, "target"))
	assertNoLeftovers(t, wt)
}

func clonedFrom(t *testing.T, wt string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(wt, "target", "debug", "deps", "libdep.rlib"))
	require.NoError(t, err)
	return string(data)
}

func TestCargoTarget_ClonesTree(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	deps := filepath.Join(src, "target", "debug", "deps")
	require.NoError(t, os.Symlink("libdep.rlib", filepath.Join(deps, "rel")))
	require.NoError(t, os.Symlink(filepath.Join(deps, "libdep.rlib"), filepath.Join(src, "target", "debug", "abs")))
	exe := filepath.Join(src, "target", "debug", "app")
	write(t, exe, "bin")
	require.NoError(t, os.Chmod(exe, 0o755))
	ro := filepath.Join(src, "target", "debug", "build", "ro")
	write(t, filepath.Join(ro, "gen"), "generated")
	require.NoError(t, os.Chmod(ro, 0o555))
	dest := rustWorktree(t, h.dir, "feat", "v1")
	t.Cleanup(func() {
		_ = os.Chmod(ro, 0o755)
		_ = os.Chmod(filepath.Join(dest, "target", "debug", "build", "ro"), 0o755)
	})

	res := cloneTarget(t, h.request(dest, src, src))

	assert.Equal(t, src, res.Source)
	assert.Empty(t, res.Skipped)
	assert.Equal(t, "from main", clonedFrom(t, dest))
	info, err := os.Stat(filepath.Join(dest, "target", "debug", "app"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
	info, err = os.Stat(filepath.Join(dest, "target", "debug", "build", "ro"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o555), info.Mode().Perm())
	rel, err := os.Readlink(filepath.Join(dest, "target", "debug", "deps", "rel"))
	require.NoError(t, err)
	assert.Equal(t, "libdep.rlib", rel)
	abs, err := os.Readlink(filepath.Join(dest, "target", "debug", "abs"))
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dest, "target", "debug", "deps", "libdep.rlib"), abs,
		"a link into the source's target must not stay pointed at it")
	assertNoLeftovers(t, dest)
}

func TestCargoTarget_PrefersBaseThenMostRecent(t *testing.T) {
	h := newCargoHub(t)
	base := built(t, rustWorktree(t, h.dir, "base", "v1"), h.hourAgo.Add(-2*time.Hour))
	older := built(t, rustWorktree(t, h.dir, "older", "v1"), h.hourAgo.Add(-time.Hour))
	newer := built(t, rustWorktree(t, h.dir, "newer", "v1"), h.hourAgo)

	anySibling := func(dest, preferred string, siblings ...string) services.CargoTargetRequest {
		req := h.request(dest, preferred, siblings...)
		req.UseSiblings = true
		return req
	}

	dest := rustWorktree(t, h.dir, "one", "v1")
	cloneTarget(t, anySibling(dest, base, older, newer, base))
	assert.Equal(t, "from base", clonedFrom(t, dest))

	dest = rustWorktree(t, h.dir, "two", "v1")
	cloneTarget(t, anySibling(dest, "", older, newer))
	assert.Equal(t, "from newer", clonedFrom(t, dest))
}

// A candidate that cannot be used gives way to the next.
func TestCargoTarget_NextCandidateWhenPreferredCannot(t *testing.T) {
	h := newCargoHub(t)
	base := built(t, rustWorktree(t, h.dir, "base", "v1"), h.hourAgo)
	write(t, filepath.Join(base, "rust-toolchain"), "1.80\n")
	other := built(t, rustWorktree(t, h.dir, "other", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")

	req := h.request(dest, base, base, other)
	req.UseSiblings = true
	res := cloneTarget(t, req)

	assert.Equal(t, other, res.Source)
}

func TestCargoTarget_Skips(t *testing.T) {
	const noSibling = "no sibling worktree with the same Cargo.lock"
	const differs = "toolchain file or Cargo config differs"
	const elsewhere = "sets build.target-dir or build.build-dir"
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, h *cargoHub, src, dest string)
		want    string
	}{
		"different lockfile": {func(t *testing.T, h *cargoHub, src, _ string) {
			write(t, filepath.Join(src, "Cargo.lock"), "v2")
		}, noSibling},
		"no cache tag": {func(t *testing.T, h *cargoHub, src, _ string) {
			write(t, filepath.Join(src, "target", "CACHEDIR.TAG"), "Signature: someone-else\n")
		}, noSibling},
		"source target is a link": {func(t *testing.T, h *cargoHub, src, _ string) {
			moved := filepath.Join(h.dir, "shared-target")
			require.NoError(t, os.Rename(filepath.Join(src, "target"), moved))
			require.NoError(t, os.Symlink(moved, filepath.Join(src, "target")))
		}, noSibling},
		"nothing built": {func(t *testing.T, h *cargoHub, src, _ string) {
			require.NoError(t, os.RemoveAll(filepath.Join(src, "target", "debug", ".fingerprint")))
		}, noSibling},
		"built after checkout": {func(t *testing.T, h *cargoHub, src, _ string) {
			setMtime(t, filepath.Join(src, "target", "debug", ".fingerprint", "dep-1", "invoked.timestamp"), time.Now().Add(time.Hour))
		}, "built after this worktree was checked out"},
		"sources older than the build": {func(t *testing.T, h *cargoHub, _, dest string) {
			setMtime(t, filepath.Join(dest, "Cargo.lock"), h.hourAgo.Add(-time.Hour))
		}, "built after this worktree was checked out"},
		"toolchain differs": {func(t *testing.T, h *cargoHub, _, dest string) {
			write(t, filepath.Join(dest, "rust-toolchain.toml"), "[toolchain]\nchannel = \"1.80\"\n")
		}, differs},
		"cargo config differs": {func(t *testing.T, h *cargoHub, src, _ string) {
			write(t, filepath.Join(src, ".cargo", "config.toml"), "[build]\nrustflags = [\"-g\"]\n")
		}, differs},
		"target already there": {func(t *testing.T, h *cargoHub, _, dest string) {
			write(t, filepath.Join(dest, "target", "mine"), "keep")
		}, "target/ already exists"},
		"CARGO_TARGET_DIR": {func(t *testing.T, h *cargoHub, _, _ string) {
			h.env["CARGO_TARGET_DIR"] = "/elsewhere"
		}, "CARGO_TARGET_DIR is set"},
		"CARGO_BUILD_TARGET_DIR": {func(t *testing.T, h *cargoHub, _, _ string) {
			h.env["CARGO_BUILD_TARGET_DIR"] = "/elsewhere"
		}, "CARGO_BUILD_TARGET_DIR is set"},
		"CARGO_BUILD_BUILD_DIR": {func(t *testing.T, h *cargoHub, _, _ string) {
			h.env["CARGO_BUILD_BUILD_DIR"] = "/elsewhere"
		}, "CARGO_BUILD_BUILD_DIR is set"},
		"build.target-dir in the worktree": {func(t *testing.T, h *cargoHub, src, dest string) {
			for _, wt := range []string{src, dest} {
				write(t, filepath.Join(wt, ".cargo", "config.toml"), "[build]\ntarget-dir = \"out\"\n")
			}
		}, elsewhere},
		"build.build-dir in cargo home": {func(t *testing.T, h *cargoHub, _, _ string) {
			write(t, filepath.Join(h.cargoHome, "config"), "build.build-dir = \"/elsewhere\"\n")
		}, elsewhere},
		"unreadable config": {func(t *testing.T, h *cargoHub, _, _ string) {
			write(t, filepath.Join(h.cargoHome, "config.toml"), "[build\n")
		}, "cannot parse"},
		"target not ignored": {func(t *testing.T, h *cargoHub, src, _ string) {
			write(t, filepath.Join(src, ".gitignore"), "")
		}, "target/ is not git-ignored there"},
		"tracked file in target": {func(t *testing.T, h *cargoHub, src, _ string) {
			write(t, filepath.Join(src, "target", "planted"), "x")
			git(t, src, "add", "-f", "target/planted")
		}, "target/ holds tracked files"},
		"tracked file in another case": {func(t *testing.T, h *cargoHub, src, _ string) {
			blob := git(t, src, "hash-object", "-w", "Cargo.toml")
			git(t, src, "update-index", "--add", "--cacheinfo", "100644,"+blob+",Target/planted")
		}, "target/ holds tracked files"},
		"config include": {func(t *testing.T, h *cargoHub, _, _ string) {
			write(t, filepath.Join(h.cargoHome, "config.toml"), "include = [\"more.toml\"]\n")
		}, "uses include"},
		"no lockfile": {func(t *testing.T, h *cargoHub, _, dest string) {
			require.NoError(t, os.Remove(filepath.Join(dest, "Cargo.lock")))
		}, "no Cargo.lock"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
			dest := rustWorktree(t, h.dir, "feat", "v1")
			tc.arrange(t, h, src, dest)
			req := h.request(dest, src, src)
			req.Clone = func(from, to string) error {
				t.Errorf("cloned %s before skipping", from)
				return copyCloner(from, to)
			}

			res := cloneTarget(t, req)

			assert.Empty(t, res.Source)
			assert.Contains(t, res.Skipped, tc.want)
			assert.NotContains(t, res.Skipped, "\n")
			if name == "target already there" {
				assert.FileExists(t, filepath.Join(dest, "target", "mine"))
				assert.NoDirExists(t, filepath.Join(dest, "target", "debug"))
				return
			}
			assertNoTarget(t, dest)
		})
	}
}

// A project that is not Rust hears nothing.
func TestCargoTarget_NotRustIsSilent(t *testing.T) {
	h := newCargoHub(t)
	dest := filepath.Join(h.dir, "feat")
	write(t, filepath.Join(dest, ".git"), "gitdir: elsewhere\n")

	res := cloneTarget(t, h.request(dest, ""))

	assert.Equal(t, services.CargoTargetResult{}, res)
}

func TestCargoTarget_SkipsWhileBuilding(t *testing.T) {
	for _, lockfile := range []string{
		"debug/.cargo-lock",
		"debug/.cargo-build-lock",
		"aarch64-apple-darwin/release/.cargo-lock",
	} {
		t.Run(lockfile, func(t *testing.T) {
			h := newCargoHub(t)
			src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
			path := filepath.Join(src, "target", filepath.FromSlash(lockfile))
			// As cargo holds it: locked, and on disk.
			cargo := filelock.New(path)
			ok, err := cargo.TryAcquire()
			require.NoError(t, err)
			require.True(t, ok)
			defer cargo.Release()
			dest := rustWorktree(t, h.dir, "feat", "v1")

			res := cloneTarget(t, h.request(dest, src, src))

			assert.Contains(t, res.Skipped, "a build is running")
			assertNoTarget(t, dest)
		})
	}
}

// A build cannot start in the source while it is being cloned.
func TestCargoTarget_HoldsBuildLockWhileCloning(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	lock := filepath.Join(src, "target", "debug", ".cargo-lock")
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, src, src)
	held := 0
	req.Clone = func(from, to string) error {
		if filelock.Held(lock) {
			held++
		}
		return copyCloner(from, to)
	}

	cloneTarget(t, req)

	assert.Positive(t, held)
	assert.False(t, filelock.Held(lock), "released afterwards")
	assert.FileExists(t, lock, "cargo's lock file is not ours to remove")
}

func TestCargoTarget_UnsupportedFilesystem(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, src, src)
	calls := 0
	req.Clone = func(_, _ string) error {
		calls++
		return fmt.Errorf("%w: nope", reflink.ErrUnsupported)
	}

	res := cloneTarget(t, req)

	assert.Equal(t, src+": the filesystem cannot clone files", res.Skipped)
	assert.Equal(t, 1, calls, "no second attempt, and no copy")
	assertNoTarget(t, dest)
}

func TestCargoTarget_FailureLeavesNothing(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, src, src)
	calls := 0
	req.Clone = func(from, to string) error {
		if calls++; calls == 2 {
			return errors.New("disk full")
		}
		return copyCloner(from, to)
	}

	res, err := services.CloneCargoTarget(context.Background(), req)

	require.ErrorContains(t, err, "disk full")
	assert.Empty(t, res.Source)
	assertNoTarget(t, dest)
}

func TestCargoTarget_InterruptLeavesNothing(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, src, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	req.Clone = func(from, to string) error {
		calls++
		cancel()
		return copyCloner(from, to)
	}

	_, err := services.CloneCargoTarget(ctx, req)

	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls)
	assertNoTarget(t, dest)
}

// A target that appears while cloning (a build in the new worktree) is
// left as it is.
func TestCargoTarget_TargetAppearingWhileCloning(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "main", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	req := h.request(dest, src, src)
	req.Clone = func(from, to string) error {
		require.NoError(t, os.MkdirAll(filepath.Join(dest, "target"), 0o755))
		return copyCloner(from, to)
	}

	res := cloneTarget(t, req)

	assert.Contains(t, res.Skipped, "target/ already exists")
	assert.Empty(t, res.Source)
	entries, err := os.ReadDir(filepath.Join(dest, "target"))
	require.NoError(t, err)
	assert.Empty(t, entries)
	assertNoLeftovers(t, dest)
}
