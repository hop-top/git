package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"hop.top/git/internal/proc"
)

// GitInterface defines the interface for git operations
type GitInterface interface {
	Clone(uri, path, branch string) error
	CloneBare(uri, path string) error
	CreateWorktree(hopspacePath, branch, path, base string, forceCreate bool, trackBranch string) error
	WorktreeRemove(hopspacePath, path string, force bool) error
	WorktreePrune(hopspacePath string) error
	WorktreeRepair(basePath string) error
	WorktreeListPorcelain(basePath string) (string, error)
	WorktreeAdd(basePath, branch, path string) error
	RevParse(dir string, args ...string) (string, error)
	IsInsideWorkTree(dir string) bool
	GetRoot(dir string) (string, error)
	MergeBase(dir, commit1, commit2 string) (string, error)
	GetDefaultBranch(uri string) (string, error)
	GetCurrentRepo() (string, error)
	GetRepoInfo() (uri, org, repo, branch string, err error)
	GetRemoteURL(dir string) (string, error)
	GetCurrentBranch(dir string) (string, error)
	GetStatus(dir string) (*Status, error)
	DeleteLocalBranch(dir, branch string) error
	HasRemoteBranch(dir, branch string) bool
	DeleteRemoteBranch(dir, branch string) error
	FetchRemote(dir, remote string) error
	ListRemoteBranches(dir string) ([]string, error)
	RunInDir(dir string, cmd string, args ...string) (string, error)
	MatchRules(ctx context.Context, worktree string, layers [][]RuleFile, paths []RulePath) ([]RuleMatch, error)
	IgnoreFiles(ctx context.Context, dir string) ([]string, error)
	PrecomposesUnicode(ctx context.Context, dir string) (bool, error)
	Run(cmd string, args ...string) (string, error)
	GetConfig(dir, key string) (string, error)
	GetConfigRegex(dir, pattern string) (map[string]string, error)
	RunGitFlowStart(dir, branchType, name, base string) error
	RunGitFlowFinish(dir, branchType, name string) error
	WorktreeMove(basePath, oldPath, newPath string) error
	RenameBranch(dir, oldBranch, newBranch string) error
	LocalBranchExists(dir, branch string) bool
	BranchExists(dir, branch string) (bool, error)
}

// Git wraps git command execution
type Git struct {
	Runner CommandRunner
	// worktreeLock: see LockingWorktrees.
	worktreeLock string
}

// CommandRunner interface for mocking
type CommandRunner interface {
	Run(cmd string, args ...string) (string, error)
	RunInDir(dir string, cmd string, args ...string) (string, error)
}

// RealRunner implements CommandRunner using os/exec
type RealRunner struct{}

// Run executes a command in the current directory
func (r *RealRunner) Run(cmd string, args ...string) (string, error) {
	return r.RunInDir("", cmd, args...)
}

// RunInDir executes a command in the specified directory.
// If dir is empty, runs in the current directory.
func (r *RealRunner) RunInDir(dir string, cmd string, args ...string) (string, error) {
	c := exec.Command(cmd, args...)
	if dir != "" {
		c.Dir = dir
	}
	c.Env = os.Environ()
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0")

	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr

	err := proc.Run(c)
	if err != nil {
		return stdout.String(), fmt.Errorf("git command failed: %s %v: %s (stderr: %s)", cmd, args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Option configures a Git wrapper. Used by New for opt-in customization
// (e.g. tests injecting an xrr-backed CommandRunner).
type Option func(*Git)

// WithRunner overrides the default RealRunner. Tests pass an
// xrr-backed runner to record/replay git invocations deterministically.
func WithRunner(r CommandRunner) Option {
	return func(g *Git) { g.Runner = r }
}

// defaultOptions are applied by every New() call before any explicit
// options. Production leaves this empty; the binary's startup wires it
// from XRR_MODE/XRR_CASSETTE_DIR via SetDefaultOptions so every git.New()
// call site gets an xrr-backed runner without threading Options through
// the codebase.
var defaultOptions []Option

// SetDefaultOptions installs Options that every subsequent New() call
// applies before any explicit options. Intended for one-shot startup
// wiring (xrr session injection) — not for concurrent reconfiguration.
// Tests that need an isolated default can call SetDefaultOptions(nil)
// in t.Cleanup.
func SetDefaultOptions(opts ...Option) {
	defaultOptions = opts
}

// New creates a new Git wrapper. Without options it uses RealRunner —
// production behavior is unchanged. defaultOptions (set by
// SetDefaultOptions at startup) are applied first, then explicit opts.
func New(opts ...Option) *Git {
	g := &Git{Runner: &RealRunner{}}
	for _, opt := range defaultOptions {
		opt(g)
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// Clone clones a repository
func (g *Git) Clone(uri, path, branch string) error {
	args := []string{"clone", "--single-branch"}
	if branch != "" {
		args = append(args, "--branch", branch)
	}
	args = append(args, uri, path)
	_, err := g.Runner.Run("git", args...)
	return err
}

// CloneBare clones a repository as a bare repository
func (g *Git) CloneBare(uri, path string) error {
	args := []string{"clone", "--bare", uri, path}
	_, err := g.Runner.Run("git", args...)
	return err
}

// LockingWorktrees returns a copy of g whose CreateWorktree leaves the
// worktree locked with reason, from before its checkout on.
func (g *Git) LockingWorktrees(reason string) GitInterface {
	locking := *g
	locking.worktreeLock = reason
	return &locking
}

// WorktreeAdd runs `git worktree add` with args in dir, locking the worktree
// with reason unless it is empty or git, before 2.33, cannot.
func WorktreeAdd(r CommandRunner, reason, dir string, args ...string) error {
	add := []string{"worktree", "add"}
	if reason != "" {
		_, err := r.RunInDir(dir, "git", slices.Concat(add, []string{"--lock", "--reason", reason}, args)...)
		// 129 is a usage error.
		if err == nil || !strings.Contains(err.Error(), "exit status 129") {
			return err
		}
	}
	_, err := r.RunInDir(dir, "git", append(add, args...)...)
	return err
}

// CreateWorktree creates a new worktree.
// If the branch exists and forceCreate is false, it links the existing branch.
// If the branch doesn't exist or forceCreate is true, it creates a new branch from base (or HEAD if base is empty).
// If trackBranch is specified, the new branch will track it (e.g., "origin/main").
func (g *Git) CreateWorktree(hopspacePath, branch, path, base string, forceCreate bool, trackBranch string) error {
	var args []string

	if forceCreate {
		// Force create a new branch
		args = append(args, "-b", branch, path)
		if base != "" {
			args = append(args, base)
		}
	} else {
		// Try to link existing branch, or create if it doesn't exist
		args = append(args, path, branch)
	}

	err := WorktreeAdd(g.Runner, g.worktreeLock, hopspacePath, args...)

	// If linking failed because branch doesn't exist, try creating it
	if err != nil && !forceCreate {
		// Check if the branch already exists before using -b
		_, branchExists := g.Runner.RunInDir(hopspacePath, "git", "rev-parse", "--verify", "refs/heads/"+branch)
		if branchExists != nil {
			// Branch doesn't exist, create it with -b.
			// --track is a boolean flag per git-worktree(1); the upstream
			// comes from the positional <commit-ish>. When trackBranch is
			// set, it IS the start-point and supersedes base. Appending
			// both --track and a separate <commit-ish> yields "too many
			// positionals" → exit 129.
			args = []string{"-b", branch, path}
			switch {
			case trackBranch != "":
				args = append(args, "--track", trackBranch)
			case base != "":
				args = append(args, base)
			}
			err = WorktreeAdd(g.Runner, g.worktreeLock, hopspacePath, args...)
		}
		// If branch exists but worktree add failed, the original error stands
	}

	return err
}

// WorktreeRemove removes a worktree
func (g *Git) WorktreeRemove(hopspacePath, path string, force bool) error {
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, path)
	_, err := g.Runner.RunInDir(hopspacePath, "git", args...)
	return err
}

// WorktreePrune prunes worktree information
func (g *Git) WorktreePrune(hopspacePath string) error {
	_, err := g.Runner.RunInDir(hopspacePath, "git", "worktree", "prune")
	return err
}

// WorktreeRepair runs `git worktree repair` in basePath. The repair subcommand
// fixes administrative files (.git/worktrees/<name>/gitdir and per-worktree
// .git pointers) when the worktree directory has been moved.
func (g *Git) WorktreeRepair(basePath string) error {
	_, err := g.Runner.RunInDir(basePath, "git", "worktree", "repair")
	return err
}

// WorktreeListPorcelain returns the raw stable porcelain v1 output of
// `git worktree list --porcelain`. Callers parse the output themselves
// (record-per-worktree, blank-line separated).
func (g *Git) WorktreeListPorcelain(basePath string) (string, error) {
	return g.Runner.RunInDir(basePath, "git", "worktree", "list", "--porcelain")
}

// WorktreeAdd registers an existing path to an existing branch. Distinct from
// CreateWorktree, which handles new-branch creation; WorktreeAdd is the
// minimal `git worktree add <path> <branch>` form used by the repair applier
// to re-register an orphan that exists on disk + in hop.json but is missing
// from git's worktree registry.
func (g *Git) WorktreeAdd(basePath, branch, path string) error {
	_, err := g.Runner.RunInDir(basePath, "git", "worktree", "add", path, branch)
	return err
}

// RevParse returns the output of git rev-parse
func (g *Git) RevParse(dir string, args ...string) (string, error) {
	return g.Runner.RunInDir(dir, "git", append([]string{"rev-parse"}, args...)...)
}

// IsInsideWorkTree checks if we are inside a git worktree
func (g *Git) IsInsideWorkTree(dir string) bool {
	out, err := g.RevParse(dir, "--is-inside-work-tree")
	return err == nil && out == "true"
}

// GetRoot returns the root of the current git repo
func (g *Git) GetRoot(dir string) (string, error) {
	return g.RevParse(dir, "--show-toplevel")
}

// MergeBase checks if a merge base exists between two commits
func (g *Git) MergeBase(dir, commit1, commit2 string) (string, error) {
	return g.Runner.RunInDir(dir, "git", "merge-base", commit1, commit2)
}

// GetDefaultBranch returns the default branch for a remote URI using git ls-remote.
// Parses the symref output to extract the branch name from refs/heads/.
func (g *Git) GetDefaultBranch(uri string) (string, error) {
	out, err := g.Runner.Run("git", "ls-remote", "--symref", uri, "HEAD")
	if err != nil {
		return "", err
	}
	lines := strings.Split(out, "\n")
	for _, line := range lines {
		parts := strings.Fields(line)
		if len(parts) >= 2 && parts[0] == "ref:" {
			ref := parts[1]
			return strings.TrimPrefix(ref, "refs/heads/"), nil
		}
	}
	return "", fmt.Errorf("could not determine default branch")
}

// GetCurrentRepo returns org/repo for current working directory
func (g *Git) GetCurrentRepo() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}

	if !g.IsInsideWorkTree(cwd) {
		return "", fmt.Errorf("not inside a git repository")
	}

	remoteURL, err := g.GetRemoteURL(cwd)
	if err != nil {
		return "", err
	}

	org, repo := parseRepoFromURL(remoteURL)
	if org == "" || repo == "" {
		return "", fmt.Errorf("could not parse repo from URL: %s", remoteURL)
	}

	return org + "/" + repo, nil
}

// GetRepoInfo returns full repo information (uri, org, repo, branch)
func (g *Git) GetRepoInfo() (uri, org, repo, branch string, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", "", "", err
	}

	if !g.IsInsideWorkTree(cwd) {
		return "", "", "", "", fmt.Errorf("not inside a git repository")
	}

	uri, err = g.GetRemoteURL(cwd)
	if err != nil {
		return "", "", "", "", err
	}

	org, repo = parseRepoFromURL(uri)
	branch, err = g.GetCurrentBranch(cwd)

	return uri, org, repo, branch, err
}

// GetRemoteURL returns the git remote URL for the current repository
func (g *Git) GetRemoteURL(dir string) (string, error) {
	out, err := g.Runner.RunInDir(dir, "git", "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("no remote 'origin' found: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// GetCurrentBranch returns the current branch name
func (g *Git) GetCurrentBranch(dir string) (string, error) {
	out, err := g.Runner.RunInDir(dir, "git", "branch", "--show-current")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// DeleteLocalBranch force-deletes a local branch
func (g *Git) DeleteLocalBranch(dir, branch string) error {
	_, err := g.Runner.RunInDir(dir, "git", "branch", "-D", branch)
	return err
}

// HasRemoteBranch checks whether a branch exists on the remote.
// Runs under a deadline (see runRemote): an unreachable origin fails
// fast instead of blocking indefinitely.
func (g *Git) HasRemoteBranch(dir, branch string) bool {
	out, err := g.runRemote(dir, "ls-remote", "--heads", "origin", branch)
	return err == nil && out != ""
}

// DeleteRemoteBranch deletes a branch from the remote, under the same
// deadline as HasRemoteBranch.
func (g *Git) DeleteRemoteBranch(dir, branch string) error {
	_, err := g.runRemote(dir, "push", "origin", "--delete", branch)
	return err
}

// FetchRemote runs `git fetch <remote>` (see FetchArgs), under the same
// deadline as HasRemoteBranch.
func (g *Git) FetchRemote(dir, remote string) error {
	_, err := g.runRemote(dir, FetchArgs(remote)...)
	return err
}

// runRemote dispatches a remote-touching git command. With the real
// runner it goes through runNetwork so the process carries a deadline.
// An injected runner (tests, xrr cassettes) never reaches the network,
// so it is used as-is and the deadline is unnecessary.
func (g *Git) runRemote(dir string, args ...string) (string, error) {
	if _, real := g.Runner.(*RealRunner); !real {
		return g.Runner.RunInDir(dir, "git", args...)
	}
	return runNetwork(dir, args...)
}

// ListRemoteBranches returns remote branch names with the origin/ prefix stripped.
// Filters out HEAD pointer lines.
func (g *Git) ListRemoteBranches(dir string) ([]string, error) {
	out, err := g.Runner.RunInDir(dir, "git", "branch", "-r")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.Contains(line, "->") {
			continue
		}
		branch := strings.TrimPrefix(line, "origin/")
		branches = append(branches, branch)
	}
	sort.Strings(branches)
	return branches, nil
}

// RunInDir executes a command in the specified directory
func (g *Git) RunInDir(dir string, cmd string, args ...string) (string, error) {
	return g.Runner.RunInDir(dir, cmd, args...)
}

// Run executes a command in the current directory
func (g *Git) Run(cmd string, args ...string) (string, error) {
	return g.Runner.Run(cmd, args...)
}

// parseRepoFromURL parses org and repo name from various git URL formats.
// Supports file://, git@, and https:// URL formats.
// Returns empty strings if the URL format is unrecognized.
func parseRepoFromURL(uri string) (org, repo string) {
	trimmed := strings.TrimSuffix(uri, ".git")

	if strings.HasPrefix(trimmed, "file://") {
		path := strings.TrimPrefix(trimmed, "file://")
		parts := strings.Split(path, "/")
		var nonEmpty []string
		for _, p := range parts {
			if p != "" {
				nonEmpty = append(nonEmpty, p)
			}
		}
		if len(nonEmpty) >= 2 {
			return nonEmpty[len(nonEmpty)-2], nonEmpty[len(nonEmpty)-1]
		}
		if len(nonEmpty) == 1 {
			return nonEmpty[0], nonEmpty[0]
		}
		return "", ""
	}

	if strings.HasPrefix(trimmed, "git@") {
		parts := strings.Split(trimmed, ":")
		if len(parts) == 2 {
			path := parts[1]
			pathParts := strings.Split(path, "/")
			if len(pathParts) >= 2 {
				return pathParts[len(pathParts)-2], pathParts[len(pathParts)-1]
			}
		}
	}

	if strings.Contains(trimmed, "://") {
		parts := strings.Split(trimmed, "/")
		if len(parts) >= 2 {
			return parts[len(parts)-2], parts[len(parts)-1]
		}
	}

	return "", ""
}

// GetConfig retrieves a git config value
func (g *Git) GetConfig(dir, key string) (string, error) {
	return g.Runner.RunInDir(dir, "git", "config", "--get", key)
}

// GetConfigRegex retrieves all git config values matching a regex pattern
func (g *Git) GetConfigRegex(dir, pattern string) (map[string]string, error) {
	out, err := g.Runner.RunInDir(dir, "git", "config", "--get-regexp", pattern)
	if err != nil {
		return nil, err
	}

	result := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		} else if len(parts) == 1 {
			result[parts[0]] = ""
		}
	}
	return result, nil
}

// WorktreeMove moves a worktree to a new path
func (g *Git) WorktreeMove(basePath, oldPath, newPath string) error {
	_, err := g.Runner.RunInDir(basePath, "git", "worktree", "move", oldPath, newPath)
	return err
}

// RenameBranch renames a local branch
func (g *Git) RenameBranch(dir, oldBranch, newBranch string) error {
	_, err := g.Runner.RunInDir(dir, "git", "branch", "-m", oldBranch, newBranch)
	return err
}

// LocalBranchExists reports whether a local branch exists. A failed probe
// reads as "no": callers that must tell absent from unknowable use
// BranchExists.
func (g *Git) LocalBranchExists(dir, branch string) bool {
	ok, err := g.BranchExists(dir, branch)
	return err == nil && ok
}

// BranchExists reports whether refs/heads/<branch> exists. Absent is
// (false, nil); a probe that could not run (not a repository, unreadable
// refs) is an error, never "absent".
//
// for-each-ref lists the ref exactly (it matches path prefixes, so the
// listing is compared whole) and exits zero for both outcomes, which the
// runner's error text cannot otherwise separate from a failure the way
// show-ref --verify's exit status would.
func (g *Git) BranchExists(dir, branch string) (bool, error) {
	ref := "refs/heads/" + branch
	out, err := g.Runner.RunInDir(dir, "git", "for-each-ref", "--format=%(refname)", ref)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == ref {
			return true, nil
		}
	}
	return false, nil
}

// RunGitFlowStart executes `git flow <type> start <name> [<base>]
// --no-worktree` in dir. --no-worktree: the caller owns the worktree the
// branch lives in, even for a type git-flow would give one of its own.
func (g *Git) RunGitFlowStart(dir, branchType, name, base string) error {
	_, err := g.Runner.RunInDir(dir, "git", GitFlowStartArgs(branchType, name, base)...)
	return err
}

// GitFlowStartArgs are the git arguments RunGitFlowStart runs.
func GitFlowStartArgs(branchType, name, base string) []string {
	args := []string{"flow", branchType, "start", name}
	if base != "" {
		args = append(args, base)
	}
	return append(args, "--no-worktree")
}

// RunGitFlowFinish executes git flow <type> finish <name>
func (g *Git) RunGitFlowFinish(dir, branchType, name string) error {
	_, err := g.Runner.RunInDir(dir, "git", "flow", branchType, "finish", name)
	return err
}
