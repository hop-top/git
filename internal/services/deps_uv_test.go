package services_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/config"
	"hop.top/git/internal/services"
)

// fakeUV stands in for `uv sync --frozen`: it makes the project
// environment in the current directory.
const fakeUV = `#!/bin/sh
echo "uv $* in $PWD" >> "$FAKE_LOG"
env=${UV_PROJECT_ENVIRONMENT:-.venv}
[ "$1" != venv ] || env=$2
mkdir -p "$env/bin" "$env/lib"
echo "home = /usr" > "$env/pyvenv.cfg"
printf '#!/bin/sh\n' > "$env/bin/python"
chmod +x "$env/bin/python"
`

func newUVFixture(t *testing.T) pyFixture {
	t.Helper()
	f := newPyFixture(t)
	f.tool(t, "uv", fakeUV)
	t.Setenv("UV_PROJECT_ENVIRONMENT", "")
	t.Setenv("UV_PYTHON", "")
	return f
}

func uvLock(content string) map[string]string {
	return map[string]string{"uv.lock": content, "pyproject.toml": "[project]\n"}
}

func detectedNames(t *testing.T, dm *services.DepsManager, wt string) []string {
	t.Helper()
	detected, err := dm.DetectInWorktree(wt)
	require.NoError(t, err)
	names := []string{}
	for _, pm := range detected {
		names = append(names, pm.Name)
	}
	slices.Sort(names)
	return names
}

func TestUV_SyncsAnEnvironmentInEachWorktree(t *testing.T) {
	f := newUVFixture(t)
	one := f.worktree(t, "one", uvLock("a\n"))
	two := f.worktree(t, "two", uvLock("a\n"))
	dm := f.manager(t, nil, nil)

	require.NoError(t, dm.EnsureDeps(one, "one"))
	require.NoError(t, dm.EnsureDeps(two, "two"))

	assertLocalVenv(t, f.hopspace, one, ".venv")
	assertLocalVenv(t, f.hopspace, two, ".venv")
	assert.Contains(t, f.calls(t), "uv sync --frozen in "+one+"\n")
	assert.Contains(t, f.calls(t), "uv sync --frozen in "+two+"\n")
}

func TestUV_WinsOverRequirementsInTheSameFolder(t *testing.T) {
	f := newUVFixture(t)
	files := uvLock("a\n")
	files["requirements.txt"] = "a\n"
	files["setup.py"] = ""
	wt := f.worktree(t, "one", files)
	dm := f.manager(t, nil, nil)

	assert.Equal(t, []string{"uv"}, detectedNames(t, dm, wt))
	require.NoError(t, dm.EnsureDeps(wt, "one"))
	assert.NoDirExists(t, filepath.Join(wt, "venv"))
	assert.NotContains(t, f.calls(t), "pip")
}

func TestUV_BesideOtherManagers(t *testing.T) {
	f := newUVFixture(t)
	files := uvLock("a\n")
	for _, name := range []string{"package.json", "package-lock.json", "go.mod", "go.sum"} {
		files[name] = "{}"
	}
	wt := f.worktree(t, "one", files)

	assert.Equal(t, []string{"go", "npm", "uv"}, detectedNames(t, f.manager(t, nil, nil), wt))
}

// Like every manager, uv is detected at the worktree root only.
func TestUV_LockfileInASubfolderIsNotDetected(t *testing.T) {
	f := newUVFixture(t)
	wt := f.worktree(t, "one", map[string]string{"api/uv.lock": "a\n"})

	assert.Empty(t, detectedNames(t, f.manager(t, nil, nil), wt))
}

func TestUV_CustomManagerNamedUVWins(t *testing.T) {
	f := newUVFixture(t)
	t.Setenv("UV_PROJECT_ENVIRONMENT", "elsewhere")
	wt := f.worktree(t, "one", uvLock("a\n"))
	custom := &config.GlobalConfig{PackageManagers: []config.PackageManagerConfig{{
		Name: "uv", DetectFiles: []string{"uv.lock"}, LockFiles: []string{"uv.lock"},
		DepsDir: ".venv", InstallCmd: []string{"sh", "-c", "UV_PROJECT_ENVIRONMENT= uv sync --group mine"},
	}}}

	require.NoError(t, f.manager(t, custom, nil).EnsureDeps(wt, "one"))

	assert.Contains(t, f.calls(t), "uv sync --group mine in "+wt)
	assertLocalVenv(t, f.hopspace, wt, ".venv")
}

func TestUV_MissingSkipsWithOneWarning(t *testing.T) {
	f := newUVFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.bin, "uv")))
	t.Setenv("PATH", f.bin)
	wt := f.worktree(t, "one", uvLock("a\n"))

	stderr := captureStderr(t, func() {
		require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))
	})

	assert.Equal(t, "warning: skipped uv dependencies: uv not found in PATH\n", stderr)
	assert.NoDirExists(t, filepath.Join(wt, ".venv"))
}

func TestUV_StaleAfterLockfileChange(t *testing.T) {
	f := newUVFixture(t)
	wt := f.worktree(t, "one", uvLock("a\n"))
	dm := f.manager(t, nil, nil)
	require.NoError(t, dm.EnsureDeps(wt, "one"))
	worktrees := map[string]string{"one": wt}

	require.NoError(t, os.WriteFile(filepath.Join(wt, "uv.lock"), []byte("b\n"), 0o644))
	issues, err := dm.Audit(worktrees)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, services.IssueStaleLocal, issues[0].Type)

	require.NoError(t, dm.Fix(issues, false))
	issues, err = dm.Audit(worktrees)
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func TestUV_ProjectEnvironmentInTheWorktree(t *testing.T) {
	f := newUVFixture(t)
	t.Setenv("UV_PROJECT_ENVIRONMENT", "envs/dev")
	wt := f.worktree(t, "one", uvLock("a\n"))
	dm := f.manager(t, nil, nil)

	require.NoError(t, dm.EnsureDeps(wt, "one"))

	assert.FileExists(t, filepath.Join(wt, "envs", "dev", services.LocalInstallMarker))
	assert.NoDirExists(t, filepath.Join(wt, ".venv"))
	issues, err := dm.Audit(map[string]string{"one": wt})
	require.NoError(t, err)
	assert.Empty(t, issues)
}

// An environment outside the worktree would be shared by every worktree,
// each sync installing its own project over the last: left to the user.
func TestUV_ProjectEnvironmentOutsideTheWorktree(t *testing.T) {
	for name, value := range map[string]string{
		"absolute": filepath.Join(t.TempDir(), "env"),
		"parent":   "../env",
		"root":     ".",
	} {
		t.Run(name, func(t *testing.T) {
			f := newUVFixture(t)
			t.Setenv("UV_PROJECT_ENVIRONMENT", value)
			wt := f.worktree(t, "one", uvLock("a\n"))
			dm := f.manager(t, nil, nil)

			stderr := captureStderr(t, func() {
				require.NoError(t, dm.EnsureDeps(wt, "one"))
			})

			assert.Equal(t, "warning: skipped uv dependencies: UV_PROJECT_ENVIRONMENT is not a directory inside the worktree\n", stderr)
			assert.Empty(t, f.calls(t))
			issues, err := dm.Audit(map[string]string{"one": wt})
			require.NoError(t, err)
			assert.Empty(t, issues)
		})
	}
}

// A repository that moved to uv still has the venv/ an earlier release
// linked for its requirements.txt: it is not copied into new worktrees,
// and its store install stays while linked.
func TestUV_SupersededPipVenvStaysAccountedFor(t *testing.T) {
	f := newUVFixture(t)
	files := uvLock("a\n")
	files["requirements.txt"] = "a\n"
	wt := f.worktree(t, "one", files)
	store := filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "venv")
	require.NoError(t, os.MkdirAll(filepath.Join(store, "lib"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(wt, "venv"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(store, "lib"), filepath.Join(wt, "venv", "lib")))
	dm := f.manager(t, nil, nil)
	dm.Registry.AddUsage("abc123/venv", "one")

	managed := services.DepsManagedPaths(dm, wt)
	assert.True(t, managed["venv"], "venv is not an ignored file to copy")
	assert.True(t, managed[".venv"])

	_, _, err := dm.GarbageCollect(map[string]string{"one": wt}, false)
	require.NoError(t, err)
	assert.DirExists(t, store)
	_, err = os.Stat(filepath.Join(wt, "venv", "lib"))
	assert.NoError(t, err)
}
