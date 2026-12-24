package services_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/config"
)

// fakeUVLogging logs each call with the settings that decide where uv
// installs and with which Python, and does with an environment what current
// uv does. `uv venv` makes it at the path given, refuses an existing one and
// clears it only when told to; `uv sync` makes the project's, recording the
// project; `uv pip` makes none. A Python named by a path must be there, and
// `uv sync --dry-run` says it would replace an environment made with another.
// FAKE_UV_REJECT is what --dry-run fails with, FAKE_UV_FAIL_VENV makes `uv
// venv` fail with the environment half made, and FAKE_UV_KILL_VENV or FAKE_UV_KILL_SYNC kill git-hop after
// that call's work.
const fakeUVLogging = `#!/bin/sh
echo "uv $* VIRTUAL_ENV=$VIRTUAL_ENV UV_PROJECT_ENVIRONMENT=$UV_PROJECT_ENVIRONMENT UV_PYTHON=$UV_PYTHON UV_VENV_CLEAR=$UV_VENV_CLEAR UV_PROJECT=$UV_PROJECT UV_WORKING_DIR=$UV_WORKING_DIR UV_SYSTEM_PYTHON=$UV_SYSTEM_PYTHON UV_PIP_SYSTEM_PYTHON=$UV_PIP_SYSTEM_PYTHON UV_BREAK_SYSTEM_PACKAGES=$UV_BREAK_SYSTEM_PACKAGES CONDA_PREFIX=$CONDA_PREFIX" >> "$FAKE_LOG"
sub=$1; shift
python=$UV_PYTHON; target=; clear=$UV_VENV_CLEAR; allow=; dry=
while [ $# -gt 0 ]; do
  case $1 in
  --python) python=$2; shift ;;
  --clear) clear=1 ;;
  --allow-existing) allow=1 ;;
  --dry-run) dry=1 ;;
  -*) ;;
  *) target=$1 ;;
  esac
  shift
done
case $python in
/*) [ -x "$python" ] || { echo "error: No interpreter found at path '$python'" >&2; exit 2; } ;;
esac
project=${UV_PROJECT_ENVIRONMENT:-.venv}
make() {
  mkdir -p "$1/bin"
  echo > "$1/pyvenv.cfg"
  echo "$python" > "$1/python-request"
  printf '#!/bin/sh\n' > "$1/bin/python"
  chmod +x "$1/bin/python"
}
case $sub in
venv)
  target=${target:-.venv}
  [ -z "$FAKE_UV_FAIL_VENV" ] || { mkdir -p "$target/half"; echo "no such python" >&2; exit 2; }
  if [ -e "$target/pyvenv.cfg" ] && [ -z "$allow" ]; then
    [ -n "$clear" ] || { echo "error: A virtual environment already exists at: $target" >&2; echo "hint: Use --clear" >&2; exit 2; }
    rm -rf "$target"
  fi
  make "$target"
  [ -z "$FAKE_UV_KILL_VENV" ] || kill -9 $PPID ;;
sync)
  if [ -n "$dry" ]; then
    [ -z "$FAKE_UV_REJECT" ] || { echo "error: $FAKE_UV_REJECT" >&2; exit 2; }
    if [ -f "$project/python-request" ] && [ "$(cat "$project/python-request")" != "$python" ]; then
      echo "Would replace project environment at: $project" >&2
    fi
    exit 0
  fi
  [ -e "$project/pyvenv.cfg" ] || make "$project"
  pwd > "$project/project"
  [ -z "$FAKE_UV_KILL_SYNC" ] || kill -9 $PPID ;;
esac
`

// uvCall is the line fakeUVLogging logs for args run for the environment at
// venv. Every other redirecting setting must have been dropped.
func uvCall(args, venv, python string) string {
	return "uv " + args + " VIRTUAL_ENV=" + venv + " UV_PROJECT_ENVIRONMENT=" +
		" UV_PYTHON=" + python + " UV_VENV_CLEAR= UV_PROJECT= UV_WORKING_DIR= UV_SYSTEM_PYTHON= " +
		"UV_PIP_SYSTEM_PYTHON= UV_BREAK_SYSTEM_PACKAGES= CONDA_PREFIX=\n"
}

const dryRun = "sync --frozen --dry-run --only-dev"

// uvLogging is a worktree of a uv project, with every redirecting setting
// pointed elsewhere and a script that hides `uv pip` from a reader of the
// command.
func uvLogging(t *testing.T) (pyFixture, string) {
	t.Helper()
	f := newUVFixture(t)
	f.tool(t, "uv", fakeUVLogging)
	for _, key := range []string{"VIRTUAL_ENV", "UV_PROJECT", "UV_WORKING_DIR", "UV_SYSTEM_PYTHON",
		"UV_PIP_SYSTEM_PYTHON", "UV_BREAK_SYSTEM_PACKAGES", "CONDA_PREFIX"} {
		t.Setenv(key, "/elsewhere")
	}
	t.Setenv("UV_VENV_CLEAR", "")
	files := uvLock("a\n")
	files["install.sh"] = "uv pip install -e .\n"
	files["docs/pyproject.toml"] = "[project]\n"
	return f, f.worktree(t, "one", files)
}

// ensure installs for wt with cmd, or uv's built-in command if cmd is nil.
func (f pyFixture) ensure(t *testing.T, wt string, cmd ...string) error {
	t.Helper()
	var hs *config.HopspaceConfig
	if cmd != nil {
		hs = &config.HopspaceConfig{PackageManagers: map[string]config.PackageManagerOverride{"uv": {InstallCmd: cmd}}}
	}
	return f.manager(t, nil, hs).EnsureDeps(wt, "one")
}

func (f pyFixture) relock(t *testing.T, wt, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(wt, "uv.lock"), []byte(content), 0o644))
	require.NoError(t, os.Remove(f.log))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

// interpreter is a Python outside any worktree.
func interpreter(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "python")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	return path
}

// uvCommands are install commands and the uv calls they make.
var uvCommands = map[string]struct {
	cmd   []string
	calls []string
}{
	"built-in":           {nil, []string{"sync --frozen"}},
	"uv pip":             {[]string{"uv", "pip", "install", "-e", "."}, []string{"pip install -e ."}},
	"sync then uv pip":   {[]string{"sh", "-c", "uv sync && uv pip install -e ."}, []string{"sync", "pip install -e ."}},
	"script file":        {[]string{"sh", "install.sh"}, []string{"pip install -e ."}},
	"uv behind variable": {[]string{"sh", "-c", `u=uv; p=pip; $u $p install -e .`}, []string{"pip install -e ."}},
}

// The requested Python makes the environment; the command then has that
// environment's interpreter, which `uv pip` installs into and `uv sync`
// keeps.
func TestUV_RequestedPythonMakesTheEnvironmentOnly(t *testing.T) {
	for name, tc := range uvCommands {
		for _, kind := range []string{"version", "path"} {
			t.Run(name+", "+kind, func(t *testing.T) {
				f, wt := uvLogging(t)
				python := "3.12"
				if kind == "path" {
					python = interpreter(t)
				}
				t.Setenv("UV_PYTHON", python)

				require.NoError(t, f.ensure(t, wt, tc.cmd...))

				venv := filepath.Join(wt, ".venv")
				want := uvCall(dryRun, venv, python) + uvCall("venv "+venv, venv, python)
				for _, call := range tc.calls {
					want += uvCall(call, venv, filepath.Join(venv, "bin", "python"))
				}
				assert.Equal(t, want, f.calls(t))
				assert.Equal(t, python, readFile(t, filepath.Join(venv, "python-request")))
			})
		}
	}
}

// Without a requested Python, a missing environment is made before the
// command: `uv pip` would otherwise take a .venv above the worktree.
func TestUV_EnvironmentExistsBeforeTheCommand(t *testing.T) {
	for name, tc := range uvCommands {
		for state, exists := range map[string]bool{"missing": false, "existing": true} {
			t.Run(name+", "+state, func(t *testing.T) {
				f, wt := uvLogging(t)
				venv := filepath.Join(wt, ".venv")
				want := uvCall("venv "+venv, venv, "")
				if exists {
					require.NoError(t, f.ensure(t, wt))
					f.relock(t, wt, "b\n")
					want = ""
				}

				require.NoError(t, f.ensure(t, wt, tc.cmd...))

				for _, call := range tc.calls {
					want += uvCall(call, venv, "")
				}
				assert.Equal(t, want, f.calls(t))
			})
		}
	}
}

// An environment made with another Python is replaced, as a plain `uv sync`
// does; one that matches is kept.
func TestUV_ExistingEnvironmentAndRequestedPython(t *testing.T) {
	for name, tc := range map[string]struct {
		request string
		kept    bool
	}{"another version": {"3.12", false}, "same version": {"3.13", true}} {
		t.Run(name, func(t *testing.T) {
			f, wt := uvLogging(t)
			venv := filepath.Join(wt, ".venv")
			t.Setenv("UV_PYTHON", "3.13")
			require.NoError(t, f.ensure(t, wt))
			own := filepath.Join(venv, "added")
			require.NoError(t, os.WriteFile(own, nil, 0o644))
			f.relock(t, wt, "b\n")
			t.Setenv("UV_PYTHON", tc.request)

			require.NoError(t, f.ensure(t, wt, "uv", "pip", "install", "x"))

			want := uvCall(dryRun, venv, tc.request)
			if tc.kept {
				assert.FileExists(t, own)
			} else {
				want += uvCall("venv "+venv, venv, tc.request)
				assert.NoFileExists(t, own)
			}
			assert.Empty(t, leftovers(t, wt))
			want += uvCall("pip install x", venv, filepath.Join(venv, "bin", "python"))
			assert.Equal(t, want, f.calls(t))
			assert.Equal(t, tc.request, readFile(t, filepath.Join(venv, "python-request")))
		})
	}
}

// A Python the project rules out ends in uv's error before anything is made,
// replaced or run.
func TestUV_RejectedPythonFailsTheInstall(t *testing.T) {
	for name, exists := range map[string]bool{"first install": false, "existing environment": true} {
		t.Run(name, func(t *testing.T) {
			f, wt := uvLogging(t)
			venv := filepath.Join(wt, ".venv")
			if exists {
				require.NoError(t, f.ensure(t, wt))
				f.relock(t, wt, "b\n")
			}
			t.Setenv("UV_PYTHON", "3.12")
			t.Setenv("FAKE_UV_REJECT", "incompatible with requires-python")

			err := f.ensure(t, wt, "uv", "pip", "install", "x")

			require.ErrorContains(t, err, "UV_PYTHON=3.12")
			require.ErrorContains(t, err, "incompatible with requires-python")
			assert.Equal(t, uvCall(dryRun, venv, "3.12"), f.calls(t))
			if exists {
				assert.FileExists(t, filepath.Join(venv, "pyvenv.cfg"))
			} else {
				assert.NoDirExists(t, venv)
			}
		})
	}
}

// Nothing git-hop sets lets uv clear an environment an override targets.
func TestUV_VenvOutsideTheWorktreeSurvives(t *testing.T) {
	f, wt := uvLogging(t)
	shared := filepath.Join(wt, "..", "shared")
	require.NoError(t, os.MkdirAll(shared, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "pyvenv.cfg"), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "precious"), nil, 0o644))

	err := f.ensure(t, wt, "sh", "-c", "uv venv ../shared")

	require.ErrorContains(t, err, "failed to install uv deps")
	assert.NotContains(t, err.Error(), "--allow-existing", "the hint is for the worktree's own")
	assert.FileExists(t, filepath.Join(shared, "precious"))
}

func TestUV_CommandMakingTheEnvironmentAgain(t *testing.T) {
	f, wt := uvLogging(t)

	err := f.ensure(t, wt, "sh", "-c", "uv venv && uv pip install x")

	require.ErrorContains(t, err, "--allow-existing")
	require.NoError(t, f.ensure(t, wt, "sh", "-c", "uv venv --allow-existing && uv pip install x"))
}

func TestUV_CommandRemovingTheEnvironmentWithARequestedPython(t *testing.T) {
	f, wt := uvLogging(t)
	t.Setenv("UV_PYTHON", "3.12")

	err := f.ensure(t, wt, "sh", "-c", "rm -rf .venv && uv venv && uv pip install x")

	require.ErrorContains(t, err, "--python")
	require.NoError(t, f.ensure(t, wt, "sh", "-c", "rm -rf .venv && uv venv --python 3.12 && uv pip install x"))
}

// A project beside the worktree's own keeps its own environment.
func TestUV_SecondProjectKeepsItsEnvironment(t *testing.T) {
	for name, env := range map[string]string{"default": "", "relative setting": "env"} {
		t.Run(name, func(t *testing.T) {
			f, wt := uvLogging(t)
			t.Setenv("UV_PROJECT_ENVIRONMENT", env)

			require.NoError(t, f.ensure(t, wt, "sh", "-c", "uv sync --frozen && (cd docs && uv sync)"))

			dir := ".venv"
			if env != "" {
				dir = env
			}
			root := readFile(t, filepath.Join(wt, dir, "project"))
			assert.Equal(t, root+"/docs", readFile(t, filepath.Join(wt, "docs", dir, "project")))
			assert.Contains(t, f.calls(t), "uv sync VIRTUAL_ENV="+filepath.Join(wt, dir)+
				" UV_PROJECT_ENVIRONMENT="+env+" ")
		})
	}
}

// pip makes its own environment, so uv run by its command needs no Python,
// and a project environment outside the worktree is not passed to it.
func TestUV_SettingsAreNotPassedToPipInstalls(t *testing.T) {
	for name, cmd := range map[string][]string{
		"uv pip": {"uv", "pip", "install", "x"},
		"script": {"sh", "install.sh"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := uvLogging(t)
			t.Setenv("UV_PYTHON", interpreter(t))
			t.Setenv("UV_PROJECT_ENVIRONMENT", t.TempDir())
			files := requirements("a\n")
			files["install.sh"] = "uv pip install x\n"
			wt := f.worktree(t, "two", files)
			hs := &config.HopspaceConfig{PackageManagers: map[string]config.PackageManagerOverride{"pip": {InstallCmd: cmd}}}

			require.NoError(t, f.manager(t, nil, hs).EnsureDeps(wt, "two"))

			calls := f.calls(t)
			assert.Contains(t, calls, uvCall("pip install x", filepath.Join(wt, "venv"), ""))
			assert.Equal(t, 1, strings.Count(calls, "uv "), calls)
		})
	}
}

// A manager the user defines under uv's name is run as written.
func TestUV_UserDefinedUVIsNotPrepared(t *testing.T) {
	f, wt := uvLogging(t)
	t.Setenv("UV_PYTHON", "3.12")
	custom := &config.GlobalConfig{PackageManagers: []config.PackageManagerConfig{{
		Name: "uv", DetectFiles: []string{"uv.lock"}, LockFiles: []string{"uv.lock"},
		DepsDir: ".venv", InstallCmd: []string{"uv", "sync"},
	}}}

	require.NoError(t, f.manager(t, custom, nil).EnsureDeps(wt, "one"))

	assert.Equal(t, uvCall("sync", filepath.Join(wt, ".venv"), ""), f.calls(t))
}

func TestUV_RequestedPythonWithoutAProject(t *testing.T) {
	f := newUVFixture(t)
	f.tool(t, "uv", fakeUVLogging)
	t.Setenv("UV_PYTHON", "3.12")
	wt := f.worktree(t, "one", map[string]string{"uv.lock": "a\n"})

	require.NoError(t, f.ensure(t, wt, "uv", "pip", "install", "x"))

	assert.NotContains(t, f.calls(t), "--dry-run")
	assert.Equal(t, "3.12", readFile(t, filepath.Join(wt, ".venv", "python-request")))
}

// A command must not run where its environment could not be made.
func TestUV_NoInstallWithoutAnEnvironment(t *testing.T) {
	f, wt := uvLogging(t)
	t.Setenv("FAKE_UV_FAIL_VENV", "1")

	err := f.ensure(t, wt, "uv", "pip", "install", "x")

	require.ErrorContains(t, err, "no such python")
	assert.NotContains(t, f.calls(t), "pip install")
}

// Killed after the environment was made or replaced, or in the command: the
// next install finishes it.
func TestUV_InterruptedPreparation(t *testing.T) {
	for name, tc := range map[string]struct {
		kill     string
		replaced bool
	}{
		"made, not installed":     {"FAKE_UV_KILL_VENV", false},
		"replaced, not installed": {"FAKE_UV_KILL_VENV", true},
		"installing":              {"FAKE_UV_KILL_SYNC", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, wt := uvLogging(t)
			if tc.replaced {
				t.Setenv("UV_PYTHON", "3.13")
				require.NoError(t, f.ensure(t, wt))
				f.relock(t, wt, "b\n")
			}
			t.Setenv("UV_PYTHON", "3.12")

			f.interrupted(t, wt, tc.kill)

			f.assertUnfinishedThenRepaired(t, wt, ".venv")
			assert.Equal(t, "3.12", readFile(t, filepath.Join(wt, ".venv", "python-request")))
		})
	}
}

func leftovers(t *testing.T, wt string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(wt, ".venv.old-*"))
	require.NoError(t, err)
	return found
}

// replacing is a worktree whose environment, holding the file "added", was
// made with 3.13, and whose next install asks for 3.12.
func replacing(t *testing.T) (pyFixture, string, string) {
	t.Helper()
	f, wt := uvLogging(t)
	venv := filepath.Join(wt, ".venv")
	t.Setenv("UV_PYTHON", "3.13")
	require.NoError(t, f.ensure(t, wt))
	require.NoError(t, os.WriteFile(filepath.Join(venv, "added"), nil, 0o644))
	f.relock(t, wt, "b\n")
	t.Setenv("UV_PYTHON", "3.12")
	return f, wt, venv
}

func TestUV_FailedReplacementKeepsTheEnvironment(t *testing.T) {
	f, wt, venv := replacing(t)
	t.Setenv("FAKE_UV_FAIL_VENV", "1")

	err := f.ensure(t, wt, "uv", "pip", "install", "x")

	require.ErrorContains(t, err, "no such python")
	assert.FileExists(t, filepath.Join(venv, "added"))
	assert.Equal(t, "3.13", readFile(t, filepath.Join(venv, "python-request")))
	assert.NoDirExists(t, filepath.Join(venv, "half"))
	assert.Empty(t, leftovers(t, wt))
	assert.NotContains(t, f.calls(t), "pip install")
}

// What cannot be removed of the old environment does not stop the install.
func TestUV_ReplacementWithAStuckOldEnvironment(t *testing.T) {
	f, wt, venv := replacing(t)
	stuck := filepath.Join(venv, "stuck")
	require.NoError(t, os.MkdirAll(stuck, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stuck, "file"), nil, 0o644))
	require.NoError(t, os.Chmod(stuck, 0o555))
	t.Cleanup(func() {
		for _, dir := range leftovers(t, wt) {
			_ = os.Chmod(filepath.Join(dir, "env", "stuck"), 0o755)
		}
	})

	require.NoError(t, f.ensure(t, wt))

	assert.Equal(t, "3.12", readFile(t, filepath.Join(venv, "python-request")))
	assert.NoFileExists(t, filepath.Join(venv, "added"))
	require.Len(t, leftovers(t, wt), 1)
}

// An environment git-hop did not make stays as it is, whatever UV_PYTHON says.
func TestUV_UsersEnvironmentSurvivesRequestedPython(t *testing.T) {
	f, wt := uvLogging(t)
	venv := filepath.Join(wt, ".venv")
	require.NoError(t, os.MkdirAll(venv, 0o755))
	for name, content := range map[string]string{"pyvenv.cfg": "", "python-request": "3.13\n", "mine": ""} {
		require.NoError(t, os.WriteFile(filepath.Join(venv, name), []byte(content), 0o644))
	}
	t.Setenv("UV_PYTHON", "3.12")

	require.NoError(t, f.ensure(t, wt))

	assert.Empty(t, f.calls(t))
	assert.FileExists(t, filepath.Join(venv, "mine"))
	assert.Equal(t, "3.13", readFile(t, filepath.Join(venv, "python-request")))
	assert.Empty(t, leftovers(t, wt))
}
