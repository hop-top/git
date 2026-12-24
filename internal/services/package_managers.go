package services

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/proc"
)

// isVendorGitIgnored reports whether vendor/ is explicitly listed in
// .gitignore. Returns false when .gitignore is missing or unreadable; the
// caller must combine this with a presence check via ShouldRunModVendor.
func isVendorGitIgnored(fs afero.Fs, worktreePath string) bool {
	gitignorePath := filepath.Join(worktreePath, ".gitignore")
	file, err := fs.Open(gitignorePath)
	if err != nil {
		return false // .gitignore doesn't exist
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skip comments and empty lines
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Check for vendor or vendor/ patterns
		if line == "vendor" || line == "vendor/" {
			return true
		}
	}
	return false
}

// IsGoVendorActive reports whether vendor/ is under git-hop's remit for the
// Go module at worktreePath.
//
// Vendor mode is "active" iff a vendor/ directory exists in the source
// tree AND is not gitignored. Two distinct failure modes motivate each
// half of the rule:
//
//   - Absent vendor/: an earlier helper (IsVendorIgnored) only checked
//     .gitignore, so a Go project with no .gitignore and no vendor/
//     wrongly reported "not ignored", which callers read as "vendor is
//     tracked, materialise it" and auto-created an unwanted vendor/.
//     Covered by TestAdd_GoProject_NoVendorWhenNotVendored.
//   - Gitignored vendor/: the repo has opted out of committing vendor/,
//     so it is the user's to manage manually. git-hop must neither report
//     its absence nor create it.
//
// This is the single rule for "may git-hop touch vendor/ here". It gates
// both the worktree-create install path (Install) and the doctor
// audit/repair path (Audit, Fix), which must never diverge: a divergence
// is what let doctor flag "missing vendor" in repos that gitignore it and
// let doctor --fix materialise the directory.
func IsGoVendorActive(fs afero.Fs, worktreePath string) bool {
	vendorPath := filepath.Join(worktreePath, "vendor")
	info, err := fs.Stat(vendorPath)
	if err != nil || !info.IsDir() {
		return false
	}
	return !isVendorGitIgnored(fs, worktreePath)
}

// ShouldRunModVendor reports whether `go mod vendor` should run for the Go
// module at worktreePath. Alias of IsGoVendorActive, kept as the
// intention-revealing name at the install call site.
func ShouldRunModVendor(fs afero.Fs, worktreePath string) bool {
	return IsGoVendorActive(fs, worktreePath)
}

// ErrBinaryNotFound is returned by Install when the package manager binary is not found in PATH.
// Callers may choose to skip installation rather than treat this as a hard error.
var ErrBinaryNotFound = fmt.Errorf("package manager binary not found in PATH")

// PackageManager represents a package manager configuration
type PackageManager struct {
	Name        string
	DetectFiles []string // Files indicating PM presence
	LockFiles   []string // Lockfile paths (in priority order)
	DepsDir     string   // Where deps get installed
	InstallCmd  []string // Install command
	// projectEnv is UV_PROJECT_ENVIRONMENT, for the built-in uv, until
	// detection resolves it against a worktree (forWorktree).
	projectEnv string
	// builtinUV marks git-hop's own uv definition. One the user defines
	// under that name is run as written (readyUV).
	builtinUV bool
	// skipReason, when set, is why this manager's install is left to the
	// user: detected, but never installed or audited.
	skipReason string
}

// HashLockfile computes SHA256 hash of lockfile (first 6 chars)
func (pm *PackageManager) HashLockfile(fs afero.Fs, lockfilePath string) (string, error) {
	file, err := fs.Open(lockfilePath)
	if err != nil {
		return "", fmt.Errorf("failed to open lockfile: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("failed to hash lockfile: %w", err)
	}

	fullHash := fmt.Sprintf("%x", hash.Sum(nil))
	return fullHash[:6], nil
}

// HashLockfileLong computes SHA256 hash of lockfile (first 12 chars for collision handling)
func (pm *PackageManager) HashLockfileLong(fs afero.Fs, lockfilePath string) (string, error) {
	file, err := fs.Open(lockfilePath)
	if err != nil {
		return "", fmt.Errorf("failed to open lockfile: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("failed to hash lockfile: %w", err)
	}

	fullHash := fmt.Sprintf("%x", hash.Sum(nil))
	return fullHash[:12], nil
}

// Install runs the install command in the target directory.
// Returns ErrBinaryNotFound if the package manager binary is not in PATH.
func (pm *PackageManager) Install(targetDir string, worktreePath string) error {
	if len(pm.InstallCmd) == 0 {
		return fmt.Errorf("no install command defined for %s", pm.Name)
	}

	// Check binary availability before attempting to run; avoids confusing
	// "exec: not found" errors and lets callers skip gracefully.
	if pm.Name != "pip" && pm.Name != "go" {
		if _, err := exec.LookPath(pm.InstallCmd[0]); err != nil {
			return fmt.Errorf("%w: %s", ErrBinaryNotFound, pm.InstallCmd[0])
		}
	}

	// pip installs into a virtual environment of the worktree.
	if pm.Name == "pip" {
		return pm.installPip(worktreePath)
	}

	// Special handling for Go - only run `go mod vendor` when vendor/
	// is actively in use (i.e. exists in the source tree and is not
	// gitignored). See ShouldRunModVendor for the rationale.
	if pm.Name == "go" {
		fs := afero.NewOsFs()
		goCmd := "go mod download"
		if ShouldRunModVendor(fs, worktreePath) {
			goCmd = "go mod download && go mod vendor"
		}

		// Check binary availability for go
		if _, err := exec.LookPath("go"); err != nil {
			return fmt.Errorf("%w: %s", ErrBinaryNotFound, "go")
		}

		cmd := exec.Command("sh", "-c", goCmd)
		cmd.Dir = worktreePath
		if err := proc.Run(cmd); err != nil {
			return fmt.Errorf("failed to run go install command: %w", err)
		}
		return nil
	}

	// uv runs with the worktree's environment activated, as pip does.
	if pm.Name == "uv" {
		return pm.runInVenv(worktreePath, filepath.Join(worktreePath, pm.DepsDir))
	}

	// For other package managers, run install command
	cmd := exec.Command(pm.InstallCmd[0], pm.InstallCmd[1:]...)
	cmd.Dir = worktreePath
	if err := proc.Run(cmd); err != nil {
		return fmt.Errorf("failed to run install command for %s: %w", pm.Name, err)
	}

	return nil
}

// Validate checks if the package manager configuration is valid
func (pm *PackageManager) Validate() error {
	if pm.Name == "" {
		return fmt.Errorf("package manager name is required")
	}
	if len(pm.DetectFiles) == 0 {
		return fmt.Errorf("package manager %s: detectFiles is required", pm.Name)
	}
	if len(pm.LockFiles) == 0 {
		return fmt.Errorf("package manager %s: lockFiles is required", pm.Name)
	}
	if pm.DepsDir == "" {
		return fmt.Errorf("package manager %s: depsDir is required", pm.Name)
	}
	if len(pm.InstallCmd) == 0 {
		return fmt.Errorf("package manager %s: installCmd is required", pm.Name)
	}

	// Check if install command is available
	if _, err := exec.LookPath(pm.InstallCmd[0]); err != nil {
		return fmt.Errorf("package manager %s: command %s not found in PATH", pm.Name, pm.InstallCmd[0])
	}

	return nil
}

// getBuiltInPackageManagers returns the built-in package manager definitions
func getBuiltInPackageManagers() []PackageManager {
	return []PackageManager{
		{
			Name:        "npm",
			DetectFiles: []string{"package.json"},
			LockFiles:   []string{"package-lock.json", "npm-shrinkwrap.json"},
			DepsDir:     "node_modules",
			InstallCmd:  []string{"npm", "ci"},
		},
		{
			Name:        "pnpm",
			DetectFiles: []string{"pnpm-lock.yaml"},
			LockFiles:   []string{"pnpm-lock.yaml"},
			DepsDir:     "node_modules",
			InstallCmd:  []string{"pnpm", "install", "--frozen-lockfile"},
		},
		{
			Name:        "yarn",
			DetectFiles: []string{"yarn.lock"},
			LockFiles:   []string{"yarn.lock"},
			DepsDir:     "node_modules",
			InstallCmd:  []string{"yarn", "install", "--frozen-lockfile"},
		},
		{
			Name:        "go",
			DetectFiles: []string{"go.mod"},
			LockFiles:   []string{"go.sum"},
			DepsDir:     "vendor",
			InstallCmd:  []string{"sh", "-c", "go mod download && go mod vendor"},
		},
		{
			Name:        "pip",
			DetectFiles: []string{"requirements.txt", "setup.py"},
			LockFiles:   []string{"requirements.txt"},
			DepsDir:     "venv",
			InstallCmd:  []string{"pip", "install", "-r", "requirements.txt"},
		},
		uvManager(),
		{
			Name:        "cargo",
			DetectFiles: []string{"Cargo.toml"},
			LockFiles:   []string{"Cargo.lock"},
			DepsDir:     "target",
			InstallCmd:  []string{"cargo", "fetch"},
		},
		{
			Name:        "composer",
			DetectFiles: []string{"composer.json"},
			LockFiles:   []string{"composer.lock"},
			DepsDir:     "vendor",
			InstallCmd:  []string{"composer", "install", "--no-dev"},
		},
		{
			Name:        "bundler",
			DetectFiles: []string{"Gemfile"},
			LockFiles:   []string{"Gemfile.lock"},
			DepsDir:     "vendor/bundle",
			InstallCmd:  []string{"bundle", "install", "--deployment"},
		},
	}
}

// LoadPackageManagers loads built-in and custom package managers from config
func LoadPackageManagers(globalConfig *config.GlobalConfig) ([]PackageManager, error) {
	// Start with built-in package managers
	pms := getBuiltInPackageManagers()
	pmMap := make(map[string]PackageManager)
	for _, pm := range pms {
		pmMap[pm.Name] = pm
	}

	// Load custom package managers from config (overrides built-in if same name)
	if globalConfig != nil && len(globalConfig.PackageManagers) > 0 {
		for _, customPM := range globalConfig.PackageManagers {
			pm := PackageManager{
				Name:        customPM.Name,
				DetectFiles: customPM.DetectFiles,
				LockFiles:   customPM.LockFiles,
				DepsDir:     customPM.DepsDir,
				InstallCmd:  customPM.InstallCmd,
			}

			// Validate custom PM
			if err := pm.Validate(); err != nil {
				return nil, fmt.Errorf("invalid custom package manager: %w", err)
			}

			// Override built-in or add new
			pmMap[pm.Name] = pm
		}
	}

	// Convert map back to slice
	result := make([]PackageManager, 0, len(pmMap))
	for _, pm := range pmMap {
		result = append(result, pm)
	}

	return result, nil
}

// DetectPackageManagers detects the package managers that install for a
// worktree: those present, less the ones another supersedes (dropSuperseded).
func DetectPackageManagers(fs afero.Fs, worktreePath string, availablePMs []PackageManager) ([]PackageManager, error) {
	detected, err := detectAllPackageManagers(fs, worktreePath, availablePMs)
	return dropSuperseded(detected), err
}

// detectAllPackageManagers detects all package managers present in a
// worktree. Callers accounting for what is already there use it: a
// superseded manager may have installed before.
func detectAllPackageManagers(fs afero.Fs, worktreePath string, availablePMs []PackageManager) ([]PackageManager, error) {
	detected := make([]PackageManager, 0)

	for _, pm := range availablePMs {
		// Check if any detect files exist
		found := false
		for _, detectFile := range pm.DetectFiles {
			filePath := filepath.Join(worktreePath, detectFile)
			exists, err := afero.Exists(fs, filePath)
			if err != nil {
				return nil, fmt.Errorf("failed to check for %s: %w", detectFile, err)
			}
			if exists {
				found = true
				break
			}
		}

		if found {
			pm = pm.forWorktree(worktreePath)
			// Verify at least one lockfile exists
			hasLockfile := false
			for _, lockFile := range pm.LockFiles {
				lockPath := filepath.Join(worktreePath, lockFile)
				exists, err := afero.Exists(fs, lockPath)
				if err != nil {
					continue
				}
				if exists {
					hasLockfile = true
					break
				}
			}

			if hasLockfile {
				detected = append(detected, pm)
			}
		}
	}

	return detected, nil
}

// FindLockfile finds the first existing lockfile from the PM's lockfile list
func (pm *PackageManager) FindLockfile(fs afero.Fs, worktreePath string) (string, error) {
	for _, lockFile := range pm.LockFiles {
		lockPath := filepath.Join(worktreePath, lockFile)
		exists, err := afero.Exists(fs, lockPath)
		if err != nil {
			continue
		}
		if exists {
			return lockPath, nil
		}
	}
	return "", fmt.Errorf("no lockfile found for %s in %s", pm.Name, worktreePath)
}

// GetDepsKey returns the key of the install for a lockfile hash, which is
// also its path under the deps store: "<hash>/<DepsDir>", e.g.
// "abc123/node_modules". The install directory is thus named like the
// DepsDir it stands in for. Node needs that: it looks for a package's
// dependencies in the directories named node_modules above the package's
// real path, so an install named anything else cannot resolve its own
// packages from one another.
func (pm *PackageManager) GetDepsKey(hash string) string {
	return hash + "/" + filepath.ToSlash(pm.DepsDir)
}

// flatDepsKey returns the key earlier releases gave the install for a
// lockfile hash, e.g. "node_modules.abc123": a directory of that name held
// the install itself. Such installs are still linked from worktrees made
// before, but no longer reused or written (see DepsManager.linkDeps).
func (pm *PackageManager) flatDepsKey(hash string) string {
	depsName := strings.ReplaceAll(pm.DepsDir, string(filepath.Separator), "_")
	return fmt.Sprintf("%s.%s", depsName, hash)
}

// isFlatDepsKey reports whether key names an install in the layout
// earlier releases wrote (flatDepsKey): one path element, no hash
// directory above it.
func isFlatDepsKey(key string) bool {
	return !strings.Contains(key, "/")
}

// ApplyOverride creates a new PackageManager with overridden install command
func (pm *PackageManager) ApplyOverride(override *config.PackageManagerOverride) *PackageManager {
	if override == nil || len(override.InstallCmd) == 0 {
		return pm
	}

	// Create a copy with overridden install command
	overridden := *pm
	overridden.InstallCmd = override.InstallCmd
	return &overridden
}

// ResolveInstallCmd resolves the install command with hierarchy:
// 1. Branch-level override (highest priority)
// 2. Repo-level override
// 3. Global package manager config (fallback)
func ResolveInstallCmd(pm PackageManager, hopspaceConfig *config.HopspaceConfig, branch string) *PackageManager {
	if hopspaceConfig == nil {
		return &pm
	}

	// Check branch-level override first
	if branchConfig, exists := hopspaceConfig.Branches[branch]; exists {
		if override, hasOverride := branchConfig.PackageManagers[pm.Name]; hasOverride {
			return pm.ApplyOverride(&override)
		}
	}

	// Check repo-level override
	if override, hasOverride := hopspaceConfig.PackageManagers[pm.Name]; hasOverride {
		return pm.ApplyOverride(&override)
	}

	// Return original (uses global config)
	return &pm
}
