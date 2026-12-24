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
		legacy := legacyDepsStorePath(m.RepoPath)
		return !pointsInto(target, DepsStorePath(m.RepoPath)) && (legacy == "" || !pointsInto(target, legacy))
	}
	if _, marked := readLocalMarker(m.fs, depsDir); marked {
		return false
	}
	_, linked := m.entryLinksInstall(depsDir, pm)
	return !linked
}

// pythonCommands are the interpreters a virtual environment is made with,
// the first one in PATH winning.
var pythonCommands = []string{"python3", "python"}

// installPip makes the virtual environment at pm.DepsDir of worktreePath,
// if it is not there yet, and runs pm's install command inside it, so
// nothing is installed into the user's global or active environment.
func (pm *PackageManager) installPip(worktreePath string) error {
	venv := filepath.Join(worktreePath, pm.DepsDir)
	if !isVenv(afero.NewOsFs(), venv) {
		i := slices.IndexFunc(pythonCommands, func(name string) bool {
			_, err := exec.LookPath(name)
			return err == nil
		})
		if i < 0 {
			return fmt.Errorf("%w: %s", ErrBinaryNotFound, pythonCommands[0])
		}
		create := exec.Command(pythonCommands[i], "-m", "venv", venv)
		create.Dir = worktreePath
		if out, err := create.CombinedOutput(); err != nil {
			return fmt.Errorf("failed to create venv: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}

	bin := filepath.Join(venv, "bin")
	if runtime.GOOS == "windows" {
		bin = filepath.Join(venv, "Scripts")
	}
	name := pm.InstallCmd[0]
	// exec resolves a bare name in git-hop's own PATH, not the command's.
	if name == filepath.Base(name) {
		if path, err := exec.LookPath(filepath.Join(bin, name)); err == nil {
			name = path
		}
	}
	install := exec.Command(name, pm.InstallCmd[1:]...)
	install.Dir = worktreePath
	install.Env = venvEnv(os.Environ(), venv, bin)
	if out, err := install.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to install pip deps: %w: %s", err, lastLine(out))
	}
	return nil
}

// venvEnv is env with the virtual environment at venv activated. Settings
// that would send an install elsewhere are dropped, and a pip from outside
// a virtual environment refuses to run.
func venvEnv(env []string, venv, bin string) []string {
	dropped := []string{"VIRTUAL_ENV", "PYTHONHOME", "PIP_TARGET", "PIP_PREFIX", "PIP_ROOT", "PIP_USER", "PIP_PYTHON", "PIP_REQUIRE_VIRTUALENV", "PATH"}
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(dropped, strings.ToUpper(key))
	})
	return append(out,
		"VIRTUAL_ENV="+venv,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PIP_REQUIRE_VIRTUALENV=1",
	)
}

// lastLine returns the last line of a command's output, where package
// managers put the reason they failed.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return lines[len(lines)-1]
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
