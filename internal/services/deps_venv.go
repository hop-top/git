package services

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/afero"
)

// A Python virtual environment holds absolute paths (its scripts) and,
// after an editable install, its worktree's own project. It is made in the
// worktree and stays there, whatever package manager made it: a local
// install (LocalReasonVenv). One git-hop did not make is the user's and is
// never touched (userEnvironment).

// venvConfigFile is the file at the root of every virtual environment.
const venvConfigFile = "pyvenv.cfg"

// isVenv reports whether dir is a virtual environment.
func isVenv(fs afero.Fs, dir string) bool {
	ok, _ := afero.Exists(fs, filepath.Join(dir, venvConfigFile))
	return ok
}

// userEnvironment reports whether depsDir holds a virtual environment
// git-hop did not make: not marked as its local install, and not linked
// into the store, as earlier releases made them. git-hop neither installs
// into it, reports it, nor replaces it.
func (m *DepsManager) userEnvironment(depsDir string, pm PackageManager) bool {
	if !isVenv(m.fs, depsDir) {
		return false
	}
	if target, ok := readSymlink(m.fs, depsDir); ok {
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(depsDir), target)
		}
		return !m.inStore(target)
	}
	if _, marked := readLocalMarker(m.fs, depsDir); marked || m.pending(depsDir) {
		return false
	}
	_, linked := m.entryLinksInstall(depsDir, pm)
	return !linked
}

// inStore reports whether target is in this hopspace's store, or in the
// one earlier releases used (legacyDepsStorePath).
func (m *DepsManager) inStore(target string) bool {
	legacy := legacyDepsStorePath(m.RepoPath)
	return pointsInto(target, DepsStorePath(m.RepoPath)) || (legacy != "" && pointsInto(target, legacy))
}

// pythonCommands are the interpreters a virtual environment is made with,
// the first one in PATH winning.
var pythonCommands = []string{"python3", "python"}

// installPip makes the virtual environment at pm.DepsDir of worktreePath,
// if it is not there with its pip, and runs pm's install command inside it,
// so nothing is installed into the user's global or active environment.
func (pm *PackageManager) installPip(worktreePath string) error {
	venv := filepath.Join(worktreePath, pm.DepsDir)
	fs := afero.NewOsFs()
	// One without pip is a creation that was interrupted.
	if _, err := exec.LookPath(filepath.Join(venvBin(venv), "pip")); err != nil || !isVenv(fs, venv) {
		if err := createVenv(worktreePath, venv); err != nil {
			return err
		}
	}
	if err := writePipConfig(fs, venv); err != nil {
		return fmt.Errorf("failed to configure pip in %s: %w", venv, err)
	}
	return pm.runInVenv(worktreePath, venv)
}

// createVenv makes a virtual environment with the first of pythonCommands
// that can: the Microsoft Store's python3 is in PATH but cannot.
func createVenv(worktreePath, venv string) error {
	var failure error
	for _, python := range pythonCommands {
		if _, err := exec.LookPath(python); err != nil {
			continue
		}
		create := exec.Command(python, "-m", "venv", venv)
		create.Dir = worktreePath
		out, err := create.CombinedOutput()
		if err == nil {
			return nil
		}
		if failure == nil {
			failure = fmt.Errorf("failed to create venv: %w: %s", err, lastLine(out))
		}
	}
	if failure == nil {
		return fmt.Errorf("%w: %s", ErrBinaryNotFound, pythonCommands[0])
	}
	return failure
}

// pipConfig undoes, for the venv it is in, settings of the user's pip
// configuration that install elsewhere. pip reads it after the user's and
// the global file, and an empty value unsets theirs; the rest of those
// files, such as the package index, still applies.
const pipConfig = `[global]
target =
prefix =
root =
user = false

[install]
target =
prefix =
root =
user = false
`

// writePipConfig writes pipConfig into venv, unless it has one already.
func writePipConfig(fs afero.Fs, venv string) error {
	name := "pip.conf"
	if runtime.GOOS == "windows" {
		name = "pip.ini"
	}
	path := filepath.Join(venv, name)
	if ok, err := afero.Exists(fs, path); err != nil || ok {
		return err
	}
	return afero.WriteFile(fs, path, []byte(pipConfig), 0o644)
}

func venvBin(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venv, "Scripts")
	}
	return filepath.Join(venv, "bin")
}

// runInVenv runs pm's install command in worktreePath with the virtual
// environment at venv activated.
func (pm *PackageManager) runInVenv(worktreePath, venv string) error {
	bin := venvBin(venv)
	name := pm.InstallCmd[0]
	// exec resolves a bare name in git-hop's own PATH, not the command's.
	if name == filepath.Base(name) {
		if path, err := exec.LookPath(filepath.Join(bin, name)); err == nil {
			name = path
		}
	}
	settings, err := pm.readyUV(worktreePath, venv)
	if err != nil {
		return err
	}
	install := exec.Command(name, pm.InstallCmd[1:]...)
	install.Dir = worktreePath
	// PWD as exec sets it when Env is left nil.
	install.Env = append(append(venvEnv(os.Environ(), worktreePath, venv), settings...), "PWD="+worktreePath)
	if out, err := install.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to install %s deps: %w: %s%s", pm.Name, err, lastLine(out), pm.uvHint(venv, out))
	}
	return nil
}

// redirecting are the settings that send pip or uv to another environment
// or project. For `uv pip`, UV_PYTHON is one: it names the environment
// installed into, ahead of VIRTUAL_ENV.
var redirecting = []string{
	"VIRTUAL_ENV", "CONDA_PREFIX", "PYTHONHOME", "PATH",
	"PIP_TARGET", "PIP_PREFIX", "PIP_ROOT", "PIP_USER", "PIP_PYTHON", "PIP_REQUIRE_VIRTUALENV",
	"UV_PROJECT", "UV_WORKING_DIR", "UV_WORKING_DIRECTORY", "UV_NO_PROJECT",
	"UV_SYSTEM_PYTHON", "UV_PIP_SYSTEM_PYTHON", "UV_BREAK_SYSTEM_PACKAGES",
	uvPython,
}

// venvEnv is env with the virtual environment at venv activated. The
// redirecting settings are dropped, as is a UV_PROJECT_ENVIRONMENT that is
// not inside worktreePath, and a pip from outside a virtual environment
// refuses to run.
func venvEnv(env []string, worktreePath, venv string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		key, value, _ := strings.Cut(kv, "=")
		if strings.EqualFold(key, uvProjectEnvironment) {
			_, ok := inWorktree(worktreePath, value)
			return !ok
		}
		return slices.Contains(redirecting, strings.ToUpper(key))
	})
	return append(out,
		"VIRTUAL_ENV="+venv,
		"PATH="+venvBin(venv)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PIP_REQUIRE_VIRTUALENV=1",
	)
}

// lastLine returns the last line of a command's output, where package
// managers put the reason they failed.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return lines[len(lines)-1]
}

// missingTool names the program an install for worktreePath needs that is
// not in PATH.
func (pm *PackageManager) missingTool(worktreePath string) (string, bool) {
	found := func(name string) bool {
		_, err := exec.LookPath(name)
		return err == nil
	}
	if pm.Name == "pip" {
		if ownVenv(filepath.Join(worktreePath, pm.DepsDir)) || slices.ContainsFunc(pythonCommands, found) {
			return "", false
		}
		return pythonCommands[0], true
	}
	// A path is relative to the worktree; only a bare name is looked up.
	if len(pm.InstallCmd) == 0 || pm.InstallCmd[0] != filepath.Base(pm.InstallCmd[0]) || found(pm.InstallCmd[0]) {
		return "", false
	}
	return pm.InstallCmd[0], true
}

// ownVenv reports whether dir is a virtual environment of the worktree
// itself, which an install updates with its own pip. Links into the store
// go before an install, so what they show does not count.
func ownVenv(dir string) bool {
	for _, path := range []string{dir, filepath.Join(dir, venvConfigFile)} {
		if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// missingBinary names the program a Python manager needs when it is not in
// PATH; ok is false for other managers, which are skipped silently.
func (pm *PackageManager) missingBinary() (string, bool) {
	switch pm.Name {
	case "pip":
		return pythonCommands[0], true
	case "uv":
		return pm.InstallCmd[0], true
	}
	return "", false
}
