package services

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/output"
	"hop.top/git/internal/state"
)

// uvProjectEnvironment is uv's setting for where the project environment
// goes, instead of .venv.
const uvProjectEnvironment = "UV_PROJECT_ENVIRONMENT"

// uvPython is uv's setting for the Python to use: what `uv sync` and `uv
// venv` make an environment with, and what `uv pip` installs into.
const uvPython = "UV_PYTHON"

// uvManager is the built-in definition of uv. Its environment is a virtual
// environment, so it stays in the worktree; packages are shared through
// uv's own cache. UV_PROJECT_ENVIRONMENT is honoured when it names a
// directory inside the worktree. One elsewhere would be shared by every
// worktree, each sync putting its own project over the last, so git-hop
// leaves it alone.
func uvManager() PackageManager {
	pm := PackageManager{
		Name:        "uv",
		DetectFiles: []string{"uv.lock"},
		LockFiles:   []string{"uv.lock"},
		DepsDir:     ".venv",
		InstallCmd:  []string{"uv", "sync", "--frozen"},
		builtinUV:   true,
	}
	pm.projectEnv = os.Getenv(uvProjectEnvironment)
	return pm
}

// forWorktree returns pm as it applies to worktreePath: with
// UV_PROJECT_ENVIRONMENT, relative or absolute, as its DepsDir if that
// resolves to a directory inside the worktree, links followed.
func (pm PackageManager) forWorktree(worktreePath string) PackageManager {
	if pm.projectEnv == "" {
		return pm
	}
	rel, ok := inWorktree(worktreePath, pm.projectEnv)
	if !ok {
		pm.skipReason = uvProjectEnvironment + " is not a directory inside the worktree"
		return pm
	}
	pm.DepsDir = rel
	return pm
}

// inWorktree returns dir, absolute or relative to worktreePath, relative to
// it; ok is false unless it is a directory inside it, links followed.
func inWorktree(worktreePath, dir string) (string, bool) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(worktreePath, dir)
	}
	rel, err := filepath.Rel(state.ResolvePath(worktreePath), state.ResolvePath(dir))
	return rel, err == nil && filepath.IsLocal(rel) && rel != "."
}

// dropSuperseded removes pip when uv was detected: uv.lock wins over the
// requirements.txt or setup.py beside it.
func dropSuperseded(detected []PackageManager) []PackageManager {
	named := func(name string) func(PackageManager) bool {
		return func(pm PackageManager) bool { return pm.Name == name }
	}
	if !slices.ContainsFunc(detected, named("uv")) {
		return detected
	}
	return slices.DeleteFunc(detected, named("pip"))
}

// readyUV readies the environment at venv before the built-in uv's install
// command runs, and returns the settings to run that command with. The
// command may be anything, `uv pip` in a script included, so none of this
// depends on what it says.
//
// A missing environment is made first, or `uv pip` takes a .venv above the
// worktree. With UV_PYTHON, uv is first asked, without changing anything,
// whether the project accepts that Python and whether a plain `uv sync`
// would replace the environment (replaceVenv). The command gets the environment's own
// interpreter as UV_PYTHON, which keeps `uv pip` and `uv sync` in it.
//
// The environment is git-hop's: one it did not make is never installed into
// (userEnvironment).
func (pm *PackageManager) readyUV(worktreePath, venv string) ([]string, error) {
	if !pm.builtinUV {
		return nil, nil
	}
	fs := afero.NewOsFs()
	requested := os.Getenv(uvPython)

	var settings []string
	if requested != "" {
		settings = append(settings, uvPython+"="+venvPython(venv))
		if ok, _ := afero.Exists(fs, filepath.Join(worktreePath, "pyproject.toml")); ok {
			// --only-dev: the project's own dependencies are not looked at.
			out, err := prepareUV(worktreePath, venv, "sync", "--frozen", "--dry-run", "--only-dev")
			if err != nil {
				return nil, fmt.Errorf("failed to check UV_PYTHON=%s against the project: %w: %s",
					requested, err, strings.TrimSpace(string(out)))
			}
			if bytes.Contains(out, []byte("Would replace ")) && isVenv(fs, venv) {
				if err := replaceVenv(worktreePath, venv); err != nil {
					return nil, err
				}
			}
		}
	}
	if !isVenv(fs, venv) {
		if err := createVenvWithUV(worktreePath, venv); err != nil {
			return nil, err
		}
	}
	return settings, nil
}

func createVenvWithUV(worktreePath, venv string) error {
	if out, err := prepareUV(worktreePath, venv, "venv", venv); err != nil {
		return fmt.Errorf("failed to create %s: %w: %s", venv, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// replaceVenv makes the environment at venv anew. The old one is moved aside
// and put back if uv fails. Removing it in place, as `uv venv --clear` does,
// can stop halfway and leave a folder uv refuses from then on.
func replaceVenv(worktreePath, venv string) error {
	aside, err := os.MkdirTemp(filepath.Dir(venv), filepath.Base(venv)+".old-")
	if err != nil {
		return fmt.Errorf("failed to replace %s: %w", venv, err)
	}
	old := filepath.Join(aside, "env")
	if err := os.Rename(venv, old); err != nil {
		_ = os.Remove(aside)
		return fmt.Errorf("failed to replace %s: %w", venv, err)
	}
	if err := createVenvWithUV(worktreePath, venv); err != nil {
		if restore := errors.Join(os.RemoveAll(venv), os.Rename(old, venv)); restore != nil {
			return fmt.Errorf("%w; the previous environment is in %s: %w", err, old, restore)
		}
		_ = os.Remove(aside)
		return err
	}
	if err := os.RemoveAll(aside); err != nil {
		output.Warn("could not remove the previous environment, delete %s: %v", aside, err)
	}
	return nil
}

// prepareUV runs uv for worktreePath with the user's UV_PYTHON.
func prepareUV(worktreePath, venv string, args ...string) ([]byte, error) {
	cmd := exec.Command("uv", args...)
	cmd.Dir = worktreePath
	cmd.Env = append(venvEnv(os.Environ(), worktreePath, venv), "PWD="+worktreePath)
	if requested := os.Getenv(uvPython); requested != "" {
		cmd.Env = append(cmd.Env, uvPython+"="+requested)
	}
	return cmd.CombinedOutput()
}

// uvHint says how to change a command of the built-in uv that failed, with
// output out, over what readyUV did.
func (pm *PackageManager) uvHint(venv string, out []byte) string {
	if !pm.builtinUV {
		return ""
	}
	for _, path := range []string{pm.DepsDir, venv} {
		if bytes.Contains(out, []byte("environment already exists at: "+path+"\n")) {
			return "; git-hop made it before the command: give that `uv venv` --allow-existing"
		}
	}
	if os.Getenv(uvPython) != "" && bytes.Contains(out, []byte("No interpreter found at path")) {
		return "; UV_PYTHON names the environment's interpreter: a command removing it " +
			"must give its next `uv venv` --python"
	}
	return ""
}

func venvPython(venv string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venvBin(venv), "python.exe")
	}
	return filepath.Join(venvBin(venv), "python")
}
