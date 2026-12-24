package services_test

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/config"
	"hop.top/git/internal/docker"
	"hop.top/git/internal/services"
)

// A virtual environment holds absolute paths and, after an editable
// install, its worktree's own project, so it is made in the worktree and
// stays there: never moved to the store, never linked into another
// worktree.

// fakePython stands in for `python -m venv DIR`: the venv it makes has a
// pip that logs what it is run with, installs a "package" into DIR and
// fails when FAKE_PIP_FAIL is set.
const fakePython = `#!/bin/sh
[ "$1 $2" = "-m venv" ] || exit 2
mkdir -p "$3/bin" "$3/lib"
echo "home = /usr" > "$3/pyvenv.cfg"
[ -z "$FAKE_VENV_KILL" ] || { kill -9 $PPID; exit 1; }
cat > "$3/bin/pip" <<'EOF'
#!/bin/sh
venv=$(cd "$(dirname "$0")/.." && pwd)
echo "venv-pip $* VIRTUAL_ENV=$VIRTUAL_ENV PIP_TARGET=$PIP_TARGET PYTHONHOME=$PYTHONHOME REQUIRE=$PIP_REQUIRE_VIRTUALENV" >> "$FAKE_LOG"
[ -z "$FAKE_PIP_FAIL" ] || exit 1
echo installed > "$venv/lib/installed"
EOF
chmod +x "$3/bin/pip"
`

// fakeGlobalPip is the pip of the user's own environment: nothing may run it.
const fakeGlobalPip = `#!/bin/sh
echo "global-pip $*" >> "$FAKE_LOG"
`

type pyFixture struct {
	hopspace, bin, log string
}

func newPyFixture(t *testing.T) pyFixture {
	t.Helper()
	hopspace := setupDepsTestDir(t)
	f := pyFixture{hopspace: hopspace, bin: t.TempDir(), log: filepath.Join(t.TempDir(), "py.log")}
	f.tool(t, "python3", fakePython)
	f.tool(t, "pip", fakeGlobalPip)
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("FAKE_LOG", f.log)
	t.Setenv("VIRTUAL_ENV", "")
	return f
}

func (f pyFixture) tool(t *testing.T, name, script string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.bin, name), []byte(script), 0o755))
}

func (f pyFixture) calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

func (f pyFixture) worktree(t *testing.T, branch string, files map[string]string) string {
	t.Helper()
	wt := filepath.Join(f.hopspace, "hops", branch)
	require.NoError(t, os.MkdirAll(wt, 0o755))
	for name, content := range files {
		path := filepath.Join(wt, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return wt
}

func (f pyFixture) manager(t *testing.T, custom *config.GlobalConfig, hs *config.HopspaceConfig) *services.DepsManager {
	t.Helper()
	fs := afero.NewOsFs()
	pms, err := services.LoadPackageManagers(custom)
	require.NoError(t, err)
	registry, err := services.LoadRegistry(fs, f.hopspace)
	require.NoError(t, err)
	return services.NewDepsManagerFromParts(fs, f.hopspace, registry, pms, hs)
}

func requirements(content string) map[string]string {
	return map[string]string{"requirements.txt": content}
}

func assertLocalVenv(t *testing.T, hopspace, wt, dir string) {
	t.Helper()
	venv := filepath.Join(wt, dir)
	info, err := os.Lstat(venv)
	require.NoError(t, err)
	require.True(t, info.IsDir(), "%s must be a real directory in the worktree", dir)
	for _, name := range []string{"pyvenv.cfg", "bin", "lib"} {
		entry, err := os.Lstat(filepath.Join(venv, name))
		require.NoError(t, err)
		assert.Zero(t, entry.Mode()&os.ModeSymlink, "%s/%s must not link into the store", dir, name)
	}
	assert.FileExists(t, filepath.Join(venv, services.LocalInstallMarker))
	store, err := filepath.Glob(filepath.Join(services.DepsStorePath(hopspace), "*", dir))
	require.NoError(t, err)
	assert.Empty(t, store, "no virtual environment in the store")
}

func TestVenv_PipMakesOnePerWorktreeAndInstallsIntoIt(t *testing.T) {
	f := newPyFixture(t)
	one := f.worktree(t, "one", requirements("-e .\n"))
	two := f.worktree(t, "two", requirements("-e .\n"))
	dm := f.manager(t, nil, nil)

	require.NoError(t, dm.EnsureDeps(one, "one"))
	require.NoError(t, dm.EnsureDeps(two, "two"))

	assertLocalVenv(t, f.hopspace, one, "venv")
	assertLocalVenv(t, f.hopspace, two, "venv")
	calls := f.calls(t)
	assert.Contains(t, calls, "venv-pip install -r requirements.txt VIRTUAL_ENV="+one+"/venv")
	assert.Contains(t, calls, "venv-pip install -r requirements.txt VIRTUAL_ENV="+two+"/venv")
	assert.NotContains(t, calls, "global-pip")
}

func TestVenv_PipEnvironmentCannotRedirectTheInstall(t *testing.T) {
	f := newPyFixture(t)
	t.Setenv("PIP_TARGET", t.TempDir())
	t.Setenv("PYTHONHOME", t.TempDir())
	wt := f.worktree(t, "one", requirements("a\n"))

	require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	assert.Contains(t, f.calls(t), "PIP_TARGET= PYTHONHOME= REQUIRE=1\n")
}

func TestVenv_PipInstallOverrideRunsInTheWorktreeVenv(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "ml", requirements("a\n"))
	hs := &config.HopspaceConfig{}
	hs.PackageManagers = map[string]config.PackageManagerOverride{
		"pip": {InstallCmd: []string{"sh", "-c", "pip install -r requirements.txt -r requirements-ml.txt"}},
	}

	require.NoError(t, f.manager(t, nil, hs).EnsureDeps(wt, "ml"))

	calls := f.calls(t)
	assert.Contains(t, calls, "venv-pip install -r requirements.txt -r requirements-ml.txt VIRTUAL_ENV="+wt+"/venv")
	assert.NotContains(t, calls, "global-pip")
}

// The poetry example in the docs: a custom manager whose install makes
// .venv in the worktree (virtualenvs.in-project). It must stay there.
func TestVenv_CustomManagerVenvStaysInTheWorktree(t *testing.T) {
	f := newPyFixture(t)
	f.tool(t, "poetry", "#!/bin/sh\npython3 -m venv .venv\n")
	wt := f.worktree(t, "one", map[string]string{"poetry.lock": "x\n"})
	custom := &config.GlobalConfig{PackageManagers: []config.PackageManagerConfig{{
		Name: "poetry", DetectFiles: []string{"poetry.lock"}, LockFiles: []string{"poetry.lock"},
		DepsDir: ".venv", InstallCmd: []string{"poetry", "install", "--no-root"},
	}}}

	require.NoError(t, f.manager(t, custom, nil).EnsureDeps(wt, "one"))

	assertLocalVenv(t, f.hopspace, wt, ".venv")
}

func TestVenv_PipWithoutPythonSkipsWithOneWarning(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", requirements("a\n"))
	require.NoError(t, os.Remove(filepath.Join(f.bin, "python3")))
	t.Setenv("PATH", f.bin)

	stderr := captureStderr(t, func() {
		require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))
	})

	assert.Equal(t, "warning: skipped pip dependencies: python3 not found in PATH\n", stderr)
	assert.NoDirExists(t, filepath.Join(wt, "venv"))
	assert.Empty(t, f.calls(t))

	setup := services.SetUpWorktree(afero.NewOsFs(), docker.New(),
		services.EnvTarget{Root: wt, HopspacePath: f.hopspace, Branch: "one"}, nil)
	assert.False(t, setup.DepsInstalled, "nothing was installed")
}

// python is used when there is no python3.
func TestVenv_PipFallsBackToPython(t *testing.T) {
	f := newPyFixture(t)
	require.NoError(t, os.Rename(filepath.Join(f.bin, "python3"), filepath.Join(f.bin, "python")))
	// /usr/bin may have a python3 of its own: only the fake bin and /bin's
	// shell tools, linked in one by one.
	for _, tool := range []string{"mkdir", "cat", "chmod", "dirname"} {
		path := filepath.Join("/bin", tool)
		if _, err := os.Stat(path); err != nil {
			path = filepath.Join("/usr/bin", tool)
		}
		require.NoError(t, os.Symlink(path, filepath.Join(f.bin, tool)))
	}
	t.Setenv("PATH", f.bin)
	wt := f.worktree(t, "one", requirements("a\n"))

	require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	assertLocalVenv(t, f.hopspace, wt, "venv")
}

func TestVenv_PipNothingWithoutRequirements(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", map[string]string{"setup.py": "from setuptools import setup\n"})
	dm := f.manager(t, nil, nil)

	detected, err := dm.DetectInWorktree(wt)
	require.NoError(t, err)
	assert.Empty(t, detected)
	require.NoError(t, dm.EnsureDeps(wt, "one"))
	assert.NoDirExists(t, filepath.Join(wt, "venv"))
	assert.Empty(t, f.calls(t))
}

func TestVenv_PipFailedInstallRemovesTheVenvItMade(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", requirements("a\n"))
	t.Setenv("FAKE_PIP_FAIL", "1")

	require.Error(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	assert.NoDirExists(t, filepath.Join(wt, "venv"), "a half-made venv would pass for the user's own")
}

func TestVenv_PipStaleAfterRequirementsChange(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", requirements("a\n"))
	dm := f.manager(t, nil, nil)
	require.NoError(t, dm.EnsureDeps(wt, "one"))
	worktrees := map[string]string{"one": wt}

	issues, err := dm.Audit(worktrees)
	require.NoError(t, err)
	require.Empty(t, issues)

	require.NoError(t, os.WriteFile(filepath.Join(wt, "venv", "added-by-user"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "requirements.txt"), []byte("b\n"), 0o644))
	issues, err = dm.Audit(worktrees)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, services.IssueStaleLocal, issues[0].Type)

	require.NoError(t, dm.Fix(issues, false))
	assert.FileExists(t, filepath.Join(wt, "venv", "added-by-user"), "refreshed in place")
	issues, err = dm.Audit(worktrees)
	require.NoError(t, err)
	assert.Empty(t, issues)

	_, _, err = dm.GarbageCollect(worktrees, false)
	require.NoError(t, err)
	assert.DirExists(t, filepath.Join(wt, "venv"))
}

func TestVenv_UsersOwnEnvironmentIsLeftAlone(t *testing.T) {
	for name, make := range map[string]func(t *testing.T, venv string){
		"directory": func(t *testing.T, venv string) {
			require.NoError(t, os.MkdirAll(venv, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = /opt\n"), 0o644))
		},
		"link to an environment elsewhere": func(t *testing.T, venv string) {
			elsewhere := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "pyvenv.cfg"), []byte("home = /opt\n"), 0o644))
			require.NoError(t, os.Symlink(elsewhere, venv))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPyFixture(t)
			wt := f.worktree(t, "one", requirements("a\n"))
			venv := filepath.Join(wt, "venv")
			make(t, venv)
			before, err := os.Lstat(venv)
			require.NoError(t, err)
			dm := f.manager(t, nil, nil)
			worktrees := map[string]string{"one": wt}

			require.NoError(t, dm.EnsureDeps(wt, "one"))
			issues, err := dm.Audit(worktrees)
			require.NoError(t, err)
			assert.Empty(t, issues)
			_, _, err = dm.GarbageCollect(worktrees, false)
			require.NoError(t, err)

			after, err := os.Lstat(venv)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after), "the user's environment must not be replaced")
			assert.NoFileExists(t, filepath.Join(venv, services.LocalInstallMarker))
			assert.Empty(t, f.calls(t), "nothing installed into it")
		})
	}
}

// An earlier release made the venv in the store and linked worktrees to it,
// entry by entry or as a whole. doctor reports it, --fix gives the worktree
// its own, and gc then removes the store install.
func TestVenv_StoreVenvFromEarlierReleaseIsReplaced(t *testing.T) {
	for _, layout := range []string{"per entry", "single link"} {
		t.Run(layout, func(t *testing.T) {
			f := newPyFixture(t)
			wt := f.worktree(t, "one", requirements("a\n"))
			pip := services.PackageManager{Name: "pip", LockFiles: []string{"requirements.txt"}, DepsDir: "venv"}
			hash, err := pip.HashLockfile(afero.NewOsFs(), filepath.Join(wt, "requirements.txt"))
			require.NoError(t, err)
			store := filepath.Join(services.DepsStorePath(f.hopspace), hash, "venv")
			require.NoError(t, os.MkdirAll(filepath.Join(store, "bin"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(store, "lib"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(store, "pyvenv.cfg"), []byte("home = /usr\n"), 0o644))
			require.NoError(t, os.WriteFile(services.InstallManifestPath(store),
				[]byte(`{"entries":["bin","lib","pyvenv.cfg"]}`), 0o644))
			venv := filepath.Join(wt, "venv")
			if layout == "single link" {
				require.NoError(t, os.Symlink(store, venv))
			} else {
				require.NoError(t, os.MkdirAll(venv, 0o755))
				for _, name := range []string{"bin", "lib", "pyvenv.cfg"} {
					require.NoError(t, os.Symlink(filepath.Join(store, name), filepath.Join(venv, name)))
				}
			}
			dm := f.manager(t, nil, nil)
			worktrees := map[string]string{"one": wt}

			issues, err := dm.Audit(worktrees)
			require.NoError(t, err)
			require.Len(t, issues, 1)
			assert.Equal(t, services.IssueNeedsLocal, issues[0].Type)
			assert.Equal(t, services.LocalReasonVenv, issues[0].LocalReason)

			require.NoError(t, dm.Fix(issues, false))
			assertNotLinked(t, venv)
			assert.FileExists(t, filepath.Join(venv, services.LocalInstallMarker))
			assert.DirExists(t, store, "doctor never removes a store install")

			_, _, err = dm.GarbageCollect(worktrees, false)
			require.NoError(t, err)
			assert.NoDirExists(t, store)
			assert.DirExists(t, venv)
		})
	}
}

func assertNotLinked(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Lstat(dir)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	for _, name := range []string{"pyvenv.cfg", "lib"} {
		entry, err := os.Lstat(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Zero(t, entry.Mode()&os.ModeSymlink)
	}
}

func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	prev := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = prev }()
	run()
	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return strings.ReplaceAll(string(data), "\r", "")
}
