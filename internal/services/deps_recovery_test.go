package services_test

import (
	"archive/zip"
	"os"
	"os/exec"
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

const childHopspace, childWorktree = "DEPS_TEST_CHILD_HOPSPACE", "DEPS_TEST_CHILD_WORKTREE"

// TestHelperEnsureDeps is the process interrupted runs: a fake tool kills it
// in the middle of an install.
func TestHelperEnsureDeps(t *testing.T) {
	if os.Getenv(childWorktree) == "" {
		t.Skip("run by interrupted")
	}
	f := pyFixture{hopspace: os.Getenv(childHopspace)}
	_ = f.manager(t, nil, nil).EnsureDeps(os.Getenv(childWorktree), "one")
}

// interrupted runs EnsureDeps for wt in a process that the fake tool kills,
// as Ctrl-C or a power loss would.
func (f pyFixture) interrupted(t *testing.T, wt, killSwitch string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperEnsureDeps$")
	cmd.Env = append(os.Environ(), childHopspace+"="+f.hopspace, childWorktree+"="+wt, killSwitch+"=1")
	out, err := cmd.CombinedOutput()
	require.ErrorContains(t, err, "killed", "the child must die mid-install: %s", out)
}

// assertUnfinishedThenRepaired checks that the half-built environment at
// wt/dir is still git-hop's, and that the next install finishes it.
func (f pyFixture) assertUnfinishedThenRepaired(t *testing.T, wt, dir string) {
	t.Helper()
	dm := f.manager(t, nil, nil)
	worktrees := map[string]string{"one": wt}

	issues, err := dm.Audit(worktrees)
	require.NoError(t, err)
	require.Len(t, issues, 1, "an unfinished environment is not fine")
	assert.Equal(t, services.IssueStaleLocal, issues[0].Type)
	assert.True(t, issues[0].Unfinished)

	require.NoError(t, dm.EnsureDeps(wt, "one"))
	assert.FileExists(t, filepath.Join(wt, dir, services.LocalInstallMarker))
	issues, err = dm.Audit(worktrees)
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func TestRecovery_InterruptedPipInstall(t *testing.T) {
	f := newPyFixture(t)
	f.tool(t, "python3", strings.Replace(fakePython, `echo installed > "$venv/lib/installed"`,
		"[ -z \"$FAKE_PIP_KILL\" ] || { kill -9 $PPID; exit 1; }\necho installed > \"$venv/lib/installed\"", 1))
	wt := f.worktree(t, "one", requirements("a\n"))

	f.interrupted(t, wt, "FAKE_PIP_KILL")

	f.assertUnfinishedThenRepaired(t, wt, "venv")
	assert.FileExists(t, filepath.Join(wt, "venv", "lib", "installed"))
}

// Killed while the venv was being made: it has no pip yet.
func TestRecovery_InterruptedVenvCreation(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", requirements("a\n"))

	f.interrupted(t, wt, "FAKE_VENV_KILL")
	require.NoFileExists(t, filepath.Join(wt, "venv", "bin", "pip"))

	f.assertUnfinishedThenRepaired(t, wt, "venv")
	assert.FileExists(t, filepath.Join(wt, "venv", "lib", "installed"))
}

// From the released layout the store link goes first.
func TestRecovery_InterruptedMigration(t *testing.T) {
	f := newPyFixture(t)
	f.tool(t, "python3", strings.Replace(fakePython, `echo installed > "$venv/lib/installed"`,
		"[ -z \"$FAKE_PIP_KILL\" ] || { kill -9 $PPID; exit 1; }\necho installed > \"$venv/lib/installed\"", 1))
	wt := f.worktree(t, "one", requirements("a\n"))
	store := filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "venv")
	require.NoError(t, os.MkdirAll(store, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(store, "pyvenv.cfg"), nil, 0o644))
	require.NoError(t, os.Symlink(store, filepath.Join(wt, "venv")))

	f.interrupted(t, wt, "FAKE_PIP_KILL")

	f.assertUnfinishedThenRepaired(t, wt, "venv")
}

func TestRecovery_InterruptedUVSync(t *testing.T) {
	f := newUVFixture(t)
	f.tool(t, "uv", fakeUV+"[ -z \"$FAKE_UV_KILL\" ] || kill -9 $PPID\n")
	wt := f.worktree(t, "one", uvLock("a\n"))

	f.interrupted(t, wt, "FAKE_UV_KILL")

	f.assertUnfinishedThenRepaired(t, wt, ".venv")
}

// The record of an install under way must not outlive it: a venv the user
// makes afterwards, at the same place, is theirs.
func TestRecovery_UsersVenvAfterAnInstallIsStillTheirs(t *testing.T) {
	for name, fail := range map[string]string{"after success": "", "after failure": "1"} {
		t.Run(name, func(t *testing.T) {
			f := newPyFixture(t)
			t.Setenv("FAKE_PIP_FAIL", fail)
			wt := f.worktree(t, "one", requirements("a\n"))
			dm := f.manager(t, nil, nil)
			err := dm.EnsureDeps(wt, "one")
			assert.Equal(t, fail != "", err != nil)

			venv := filepath.Join(wt, "venv")
			require.NoError(t, os.RemoveAll(venv))
			require.NoError(t, os.MkdirAll(venv, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), nil, 0o644))
			require.NoError(t, os.Remove(f.log))

			require.NoError(t, dm.EnsureDeps(wt, "one"))
			issues, err := dm.Audit(map[string]string{"one": wt})
			require.NoError(t, err)
			assert.Empty(t, issues)
			assert.Empty(t, f.calls(t))
		})
	}
}

func missingPM() services.PackageManager {
	return services.PackageManager{
		Name: "missing", DetectFiles: []string{"m.lock"}, LockFiles: []string{"m.lock"},
		DepsDir: "mdeps", InstallCmd: []string{"no-such-tool-for-git-hop"},
	}
}

func TestMissingTool_AuditWarnsAndNamesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		tool  string
	}{
		"python": {requirements("a\n"), "python3"},
		"uv":     {uvLock("a\n"), "uv"},
		"npm":    {map[string]string{"package.json": "{}", "package-lock.json": "{}"}, "npm"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPyFixture(t)
			t.Setenv("UV_PROJECT_ENVIRONMENT", "")
			require.NoError(t, os.Remove(filepath.Join(f.bin, "python3")))
			t.Setenv("PATH", f.bin)
			wt := f.worktree(t, "one", tc.files)

			issues, err := f.manager(t, nil, nil).Audit(map[string]string{"one": wt})

			require.NoError(t, err)
			require.Len(t, issues, 1)
			assert.Equal(t, services.IssueMissingTool, issues[0].Type)
			assert.Equal(t, services.SeverityWarning, issues[0].Type.Severity())
			assert.Equal(t, tc.tool, issues[0].Tool)
		})
	}
}

// --fix goes on past a repair whose tool is missing, leaving that worktree
// as it was, and saves the registry.
func TestMissingTool_FixCarriesOn(t *testing.T) {
	hopspace := setupDepsTestDir(t)
	wt, _ := newWorktree(t, filepath.Join(hopspace, "hops", "one"), "lock\n")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "m.lock"), []byte("m\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(wt, "mdeps"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "mdeps", "kept"), nil, 0o644))
	pnpm := writerPM("node_modules", "mkdir -p node_modules/a")
	fs := afero.NewOsFs()
	registry, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, hopspace, registry,
		[]services.PackageManager{missingPM(), pnpm}, nil)
	hash, err := pnpm.HashLockfile(fs, filepath.Join(wt, "pnpm-lock.yaml"))
	require.NoError(t, err)

	err = dm.Fix([]services.Issue{
		{Type: services.IssueLocalFolder, WorktreePath: wt, Branch: "one", PM: missingPM(), ExpectedHash: "abc123"},
		{Type: services.IssueMissingDeps, WorktreePath: wt, Branch: "one", PM: pnpm, ExpectedHash: hash},
	}, false)

	require.NoError(t, err)
	require.Len(t, dm.Unfixed(), 1)
	assert.Equal(t, "missing", dm.Unfixed()[0].PM.Name)
	assert.FileExists(t, filepath.Join(wt, "mdeps", "kept"), "nothing taken down without the tool")
	_, err = os.Lstat(filepath.Join(wt, "node_modules", "a"))
	assert.NoError(t, err, "the other repair ran")
	saved, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	assert.Contains(t, saved.Entries, pnpm.GetDepsKey(hash))
}

// fakeUVLogging logs the environment settings that decide where uv installs.
const fakeUVLogging = `#!/bin/sh
echo "uv $* VIRTUAL_ENV=$VIRTUAL_ENV UV_PROJECT=$UV_PROJECT UV_WORKING_DIR=$UV_WORKING_DIR UV_SYSTEM_PYTHON=$UV_SYSTEM_PYTHON UV_PIP_SYSTEM_PYTHON=$UV_PIP_SYSTEM_PYTHON UV_BREAK_SYSTEM_PACKAGES=$UV_BREAK_SYSTEM_PACKAGES CONDA_PREFIX=$CONDA_PREFIX UV_PYTHON=$UV_PYTHON" >> "$FAKE_LOG"
mkdir -p .venv && echo > .venv/pyvenv.cfg
`

func TestUV_InstallStaysInTheWorktree(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd    []string
		python string
	}{
		"built-in sync keeps the chosen interpreter": {nil, "3.12"},
		"uv pip override":           {[]string{"uv", "pip", "install", "-e", "."}, ""},
		"uv sync --active override": {[]string{"sh", "-c", "uv sync --active"}, "3.12"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUVFixture(t)
			f.tool(t, "uv", fakeUVLogging)
			for _, key := range []string{"VIRTUAL_ENV", "UV_PROJECT", "UV_WORKING_DIR", "UV_SYSTEM_PYTHON",
				"UV_PIP_SYSTEM_PYTHON", "UV_BREAK_SYSTEM_PACKAGES", "CONDA_PREFIX"} {
				t.Setenv(key, "/elsewhere")
			}
			t.Setenv("UV_PYTHON", "3.12")
			wt := f.worktree(t, "one", uvLock("a\n"))
			var hs *config.HopspaceConfig
			if tc.cmd != nil {
				hs = &config.HopspaceConfig{PackageManagers: map[string]config.PackageManagerOverride{"uv": {InstallCmd: tc.cmd}}}
			}

			require.NoError(t, f.manager(t, nil, hs).EnsureDeps(wt, "one"))

			assert.Contains(t, f.calls(t), " VIRTUAL_ENV="+wt+"/.venv UV_PROJECT= UV_WORKING_DIR= UV_SYSTEM_PYTHON= "+
				"UV_PIP_SYSTEM_PYTHON= UV_BREAK_SYSTEM_PACKAGES= CONDA_PREFIX= UV_PYTHON="+tc.python+"\n")
		})
	}
}

// A target in the user's pip.conf must not send the install out of the venv,
// while the rest of that file, such as where packages come from, still holds.
func TestVenv_PipConfigCannotRedirectTheInstall(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not in PATH")
	}
	f := pyFixture{hopspace: setupDepsTestDir(t)}
	home, index, outside := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "outside")
	writeWheel(t, filepath.Join(index, "hopsample-1.0-py3-none-any.whl"))
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config", "pip"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config", "pip", "pip.conf"), []byte(
		"[global]\nno-index = true\nfind-links = "+index+"\ntarget = "+outside+"\n"+
			"[install]\ntarget = "+outside+"\nprefix = "+outside+"\n"), 0o644))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PIP_CONFIG_FILE", "")
	require.NoError(t, os.Unsetenv("PIP_CONFIG_FILE"))
	wt := f.worktree(t, "one", requirements("hopsample\n"))

	require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	installed, err := filepath.Glob(filepath.Join(wt, "venv", "lib", "python*", "site-packages", "hopsample"))
	require.NoError(t, err)
	assert.Len(t, installed, 1)
	assert.NoDirExists(t, outside)
}

// writeWheel writes a minimal wheel of the package "hopsample".
func writeWheel(t *testing.T, path string) {
	t.Helper()
	file, err := os.Create(path)
	require.NoError(t, err)
	defer file.Close()
	z := zip.NewWriter(file)
	for name, content := range map[string]string{
		"hopsample/__init__.py":            "",
		"hopsample-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: hopsample\nVersion: 1.0\n",
		"hopsample-1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		"hopsample-1.0.dist-info/RECORD": "hopsample/__init__.py,,\nhopsample-1.0.dist-info/METADATA,,\n" +
			"hopsample-1.0.dist-info/WHEEL,,\nhopsample-1.0.dist-info/RECORD,,\n",
	} {
		w, err := z.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
}

// The released layout in a repository that has since moved to uv.
func TestUV_SupersededPipVenvIsReportedAndRemoved(t *testing.T) {
	for _, layout := range []string{"per entry", "single link", "legacy store"} {
		t.Run(layout, func(t *testing.T) {
			f := newUVFixture(t)
			files := uvLock("a\n")
			files["requirements.txt"] = "a\n"
			wt := f.worktree(t, "one", files)
			store := filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "venv")
			if layout == "legacy store" {
				// Where earlier releases put it: cut from the hub path at
				// the data home's length.
				dataHome, err := os.MkdirTemp("", "d")
				require.NoError(t, err)
				t.Cleanup(func() { os.RemoveAll(dataHome) })
				t.Setenv("GIT_HOP_DATA_HOME", dataHome)
				require.Greater(t, len(f.hopspace), len(dataHome))
				store = filepath.Join(dataHome, f.hopspace[len(dataHome):], "deps", "venv.abc123")
			}
			require.NoError(t, os.MkdirAll(filepath.Join(store, "lib"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(store, "pyvenv.cfg"), nil, 0o644))
			venv := filepath.Join(wt, "venv")
			if layout != "per entry" {
				require.NoError(t, os.Symlink(store, venv))
			} else {
				require.NoError(t, os.MkdirAll(venv, 0o755))
				for _, name := range []string{"lib", "pyvenv.cfg"} {
					require.NoError(t, os.Symlink(filepath.Join(store, name), filepath.Join(venv, name)))
				}
			}
			dm := f.manager(t, nil, nil)
			require.NoError(t, dm.EnsureDeps(wt, "one"))
			worktrees := map[string]string{"one": wt}

			issues, err := dm.Audit(worktrees)
			require.NoError(t, err)
			require.Len(t, issues, 1)
			assert.Equal(t, services.IssueSupersededLink, issues[0].Type)

			require.NoError(t, dm.Fix(issues, false))
			assert.NoDirExists(t, venv)
			assert.DirExists(t, filepath.Join(store, "lib"), "doctor never removes a store install")
			issues, err = dm.Audit(worktrees)
			require.NoError(t, err)
			assert.Empty(t, issues)
			_, _, err = dm.GarbageCollect(worktrees, false)
			require.NoError(t, err)
			// A legacy store is removed whole, by env gc's own pass.
			if layout != "legacy store" {
				assert.NoDirExists(t, store)
			}
		})
	}
}

// A venv/ of the user's, or one pip made in the worktree, is not a leftover.
func TestUV_OwnVenvBesideUVIsNotReported(t *testing.T) {
	for name, marker := range map[string]bool{"user's": false, "local pip install": true} {
		t.Run(name, func(t *testing.T) {
			f := newUVFixture(t)
			files := uvLock("a\n")
			files["requirements.txt"] = "a\n"
			files["venv/pyvenv.cfg"] = ""
			if marker {
				files["venv/"+services.LocalInstallMarker] = "abc123\n"
			}
			wt := f.worktree(t, "one", files)
			dm := f.manager(t, nil, nil)
			require.NoError(t, dm.EnsureDeps(wt, "one"))

			issues, err := dm.Audit(map[string]string{"one": wt})

			require.NoError(t, err)
			assert.Empty(t, issues)
		})
	}
}

func TestUV_ProjectEnvironmentAbsoluteInTheWorktree(t *testing.T) {
	for _, name := range []string{"direct", "through a link to the worktree"} {
		t.Run(name, func(t *testing.T) {
			f := newUVFixture(t)
			wt := f.worktree(t, "one", uvLock("a\n"))
			base := wt
			if name != "direct" {
				base = filepath.Join(t.TempDir(), "alias")
				require.NoError(t, os.Symlink(wt, base))
			}
			t.Setenv("UV_PROJECT_ENVIRONMENT", filepath.Join(base, "env"))
			dm := f.manager(t, nil, nil)

			require.NoError(t, dm.EnsureDeps(wt, "one"))

			assert.FileExists(t, filepath.Join(wt, "env", services.LocalInstallMarker))
			issues, err := dm.Audit(map[string]string{"one": wt})
			require.NoError(t, err)
			assert.Empty(t, issues)
		})
	}
}

// A relative path can still lead out through a link.
func TestUV_ProjectEnvironmentLinkedOutOfTheWorktree(t *testing.T) {
	f := newUVFixture(t)
	t.Setenv("UV_PROJECT_ENVIRONMENT", "shared/env")
	wt := f.worktree(t, "one", uvLock("a\n"))
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(wt, "shared")))

	require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	assert.Empty(t, f.calls(t))
}

func TestVenv_SkippingAUsersEnvironmentIsNotAnInstall(t *testing.T) {
	f := newPyFixture(t)
	wt := f.worktree(t, "one", map[string]string{"requirements.txt": "a\n", "venv/pyvenv.cfg": ""})

	setup := services.SetUpWorktree(afero.NewOsFs(), docker.New(),
		services.EnvTarget{Root: wt, HopspacePath: f.hopspace, Branch: "one"}, nil)

	assert.False(t, setup.DepsInstalled)
}

// The Microsoft Store's python3 is found in PATH but cannot make a venv.
func TestVenv_PipFallsBackWhenPython3CannotMakeAVenv(t *testing.T) {
	f := newPyFixture(t)
	f.tool(t, "python3", "#!/bin/sh\nexit 49\n")
	f.tool(t, "python", fakePython)
	wt := f.worktree(t, "one", requirements("a\n"))

	require.NoError(t, f.manager(t, nil, nil).EnsureDeps(wt, "one"))

	assertLocalVenv(t, f.hopspace, wt, "venv")
}

// A worktree made where another was, with an install left unfinished there,
// does not inherit its record.
func TestRecovery_NewWorktreeAtTheSamePathStartsClean(t *testing.T) {
	f := newUVFixture(t)
	f.tool(t, "uv", fakeUV+"[ -z \"$FAKE_UV_KILL\" ] || kill -9 $PPID\n")
	wt := f.worktree(t, "one", uvLock("a\n"))
	f.interrupted(t, wt, "FAKE_UV_KILL")
	require.NoError(t, os.RemoveAll(wt))
	f.worktree(t, "one", uvLock("a\n"))
	require.NoError(t, os.MkdirAll(filepath.Join(wt, ".venv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, ".venv", "pyvenv.cfg"), nil, 0o644))
	require.NoError(t, os.Remove(f.log))

	services.SetUpWorktree(afero.NewOsFs(), docker.New(),
		services.EnvTarget{Root: wt, HopspacePath: f.hopspace, Branch: "one"}, nil)

	assert.Empty(t, f.calls(t), "the environment there is the user's")
}

func TestRecovery_DroppingRecordsLeavesOtherWorktrees(t *testing.T) {
	f := newUVFixture(t)
	f.tool(t, "uv", fakeUV+"[ -z \"$FAKE_UV_KILL\" ] || kill -9 $PPID\n")
	one := f.worktree(t, "one", uvLock("a\n"))
	two := f.worktree(t, "one-more", uvLock("a\n"))
	f.interrupted(t, one, "FAKE_UV_KILL")
	f.interrupted(t, two, "FAKE_UV_KILL")

	services.DropInstallRecords(afero.NewOsFs(), f.hopspace, one)

	issues, err := f.manager(t, nil, nil).Audit(map[string]string{"one": one, "one-more": two})
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, "one-more", issues[0].Branch)
}

// A venv linked into the store goes before the new one is made, so its
// python does not stand in for a missing one.
func TestMissingTool_StoreVenvCannotBeReplacedWithoutPython(t *testing.T) {
	f := newPyFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.bin, "python3")))
	t.Setenv("PATH", f.bin)
	wt := f.worktree(t, "one", requirements("a\n"))
	store := filepath.Join(services.DepsStorePath(f.hopspace), "abc123", "venv")
	require.NoError(t, os.MkdirAll(store, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(store, "pyvenv.cfg"), nil, 0o644))
	require.NoError(t, os.Symlink(store, filepath.Join(wt, "venv")))
	dm := f.manager(t, nil, nil)
	issues, err := dm.Audit(map[string]string{"one": wt})
	require.NoError(t, err)
	require.Len(t, issues, 1)

	tool, unrepairable := dm.Unrepairable(issues[0])

	assert.True(t, unrepairable)
	assert.Equal(t, "python3", tool)
}
