package services

import (
	"os"
	"path/filepath"
	"slices"
)

// uvProjectEnvironment is uv's setting for where the project environment
// goes, instead of .venv.
const uvProjectEnvironment = "UV_PROJECT_ENVIRONMENT"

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
	}
	if env := os.Getenv(uvProjectEnvironment); env != "" {
		if dir := filepath.Clean(env); filepath.IsLocal(dir) && dir != "." {
			pm.DepsDir = dir
		} else {
			pm.skipReason = uvProjectEnvironment + " is not a directory inside the worktree"
		}
	}
	return pm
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
