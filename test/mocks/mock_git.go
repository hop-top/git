package mocks

import (
	"context"

	"hop.top/git/internal/git"
)

// MockGit is a mock implementation of the Git interface for testing
type MockGit struct {
	Runner                *MockCommandRunner
	CreatedWorktrees      []string
	LastWorktreeBasePath  string
	LastWorktreeBranch    string
	DeletedLocalBranches  []string
	DeletedRemoteBranches []string
	RemoteBranchExists    bool
	RemoteBranches        []string
	MovedWorktrees        []string // tracks [oldPath, newPath] pairs flattened
	RenamedBranches       []string // tracks [oldBranch, newBranch] pairs flattened
	LocalBranches         []string // tracks local branches for LocalBranchExists

	// CurrentBranches maps a dir to the branch GetCurrentBranch reports
	// there; dirs not listed report "main".
	CurrentBranches map[string]string

	// StatusOverride lets tests dictate what GetStatus returns. When
	// nil, GetStatus returns a clean default.
	StatusOverride *git.Status

	// MergeBase response table, keyed by "<dir>:<c1>:<c2>". Used by
	// the repair planner's base-inference probes.
	MergeBaseResponses map[string]string
	MergeBaseErrors    map[string]error

	// HasRemoteBranchCalls records every HasRemoteBranch invocation as
	// "<dir>:<branch>". Tests assert this stays empty when the removal
	// path must not touch the network.
	HasRemoteBranchCalls []string

	// HasRemoteBranchFunc overrides HasRemoteBranch when non-nil. Tests
	// inject a blocking implementation to reproduce an unreachable
	// origin deterministically, without shelling out.
	HasRemoteBranchFunc func(dir, branch string) bool

	// WorktreeRemoveErr lets tests inject a `git worktree remove`
	// failure. WorktreeRemoveCalls records each invocation as
	// "<basePath>:<path>" so tests can assert the call was skipped when
	// the worktree is not registered.
	WorktreeRemoveErr   error
	WorktreeRemoveCalls []string

	// DeleteLocalBranchErr lets tests inject a `git branch -D` failure
	// on a branch that does exist (permission denied, locked ref).
	DeleteLocalBranchErr error
	// BranchExistsErr makes BranchExists fail, as a probe git cannot run.
	BranchExistsErr error

	// Repair-related call recorders + injectable errors.
	WorktreeRepairCalls []string
	WorktreeRepairErr   error
	WorktreeListCalls   []string
	WorktreeListOut     string
	WorktreeListErr     error
	WorktreeAddCalls    []string
	WorktreeAddErr      error
}

// MockCommandRunner is a mock implementation of CommandRunner for testing
type MockCommandRunner struct {
	Responses map[string]string
	Errors    map[string]error

	// Calls records every Run/RunInDir invocation using the same key
	// format as Responses/Errors ("<dir>:<cmd> <args>" for RunInDir,
	// "<cmd> <args>" for Run). Tests that must prove a probe was NOT
	// issued assert on this slice: a bare result check cannot tell
	// "never asked" from "asked and got a falsy answer".
	Calls []string
}

// Run executes a mocked command and returns configured responses or errors
func (m *MockCommandRunner) Run(cmd string, args ...string) (string, error) {
	key := cmd + " " + joinArgs(args)
	m.Calls = append(m.Calls, key)
	if m.Errors != nil && m.Errors[key] != nil {
		return "", m.Errors[key]
	}
	if m.Responses != nil {
		return m.Responses[key], nil
	}
	return "", nil
}

// FetchRemote mocks `git fetch <remote>` through the runner, so tests
// script its result via Responses / Errors.
func (m *MockGit) FetchRemote(dir, remote string) error {
	_, err := m.Runner.RunInDir(dir, "git", git.FetchArgs(remote)...)
	return err
}

// RunInDir executes a mocked command in a specific directory
func (m *MockCommandRunner) RunInDir(dir string, cmd string, args ...string) (string, error) {
	key := dir + ":" + cmd + " " + joinArgs(args)
	m.Calls = append(m.Calls, key)
	if m.Errors != nil && m.Errors[key] != nil {
		return "", m.Errors[key]
	}
	if m.Responses != nil {
		return m.Responses[key], nil
	}
	return "", nil
}

// CalledWith reports whether key was recorded by Run or RunInDir.
func (m *MockCommandRunner) CalledWith(key string) bool {
	for _, c := range m.Calls {
		if c == key {
			return true
		}
	}
	return false
}

// joinArgs concatenates command arguments into a single string
func joinArgs(args []string) string {
	result := ""
	for i, arg := range args {
		if i > 0 {
			result += " "
		}
		result += arg
	}
	return result
}

// Clone mocks the Clone operation
func (m *MockGit) Clone(uri, path, branch string) error {
	return nil
}

// CloneBare mocks the CloneBare operation
func (m *MockGit) CloneBare(uri, path string) error {
	return nil
}

// CreateWorktree mocks creating a worktree and tracks the operation
func (m *MockGit) CreateWorktree(hopspacePath, branch, path, base string, forceCreate bool, trackBranch string) error {
	m.CreatedWorktrees = append(m.CreatedWorktrees, path)
	m.LastWorktreeBasePath = hopspacePath
	m.LastWorktreeBranch = branch
	return nil
}

// WorktreeRemove mocks removing a worktree. Every call is recorded so
// tests can assert the removal path probed the worktree registry before
// shelling out. WorktreeRemoveErr injects a failure.
func (m *MockGit) WorktreeRemove(hopspacePath, path string, force bool) error {
	m.WorktreeRemoveCalls = append(m.WorktreeRemoveCalls, hopspacePath+":"+path)
	return m.WorktreeRemoveErr
}

// WorktreePrune mocks pruning worktree information
func (m *MockGit) WorktreePrune(hopspacePath string) error {
	return nil
}

// WorktreeRepairCallCount counts WorktreeRepair invocations for tests.
// WorktreeRepairErr lets tests inject a failure.
// WorktreeListPorcelainOut lets tests dictate the porcelain output.
// WorktreeListPorcelainErr lets tests inject a failure.
// WorktreeAddCalls flattens [basePath, branch, path] for assertions.
// WorktreeAddErr lets tests inject a failure.
//
// (Fields are added on the struct via the helpers below to avoid
// breaking existing tests that construct MockGit by literal.)
func (m *MockGit) WorktreeRepair(basePath string) error {
	m.WorktreeRepairCalls = append(m.WorktreeRepairCalls, basePath)
	return m.WorktreeRepairErr
}

func (m *MockGit) WorktreeListPorcelain(basePath string) (string, error) {
	m.WorktreeListCalls = append(m.WorktreeListCalls, basePath)
	if m.WorktreeListErr != nil {
		return "", m.WorktreeListErr
	}
	return m.WorktreeListOut, nil
}

func (m *MockGit) WorktreeAdd(basePath, branch, path string) error {
	m.WorktreeAddCalls = append(m.WorktreeAddCalls, basePath, branch, path)
	return m.WorktreeAddErr
}

// RevParse mocks git rev-parse command
func (m *MockGit) RevParse(dir string, args ...string) (string, error) {
	return "", nil
}

// IsInsideWorkTree always returns true for mock
func (m *MockGit) IsInsideWorkTree(dir string) bool {
	return true
}

// GetRoot mocks getting the repository root
func (m *MockGit) GetRoot(dir string) (string, error) {
	return "", nil
}

// MergeBase mocks checking merge base between commits. Tests can populate
// MergeBaseResponses keyed by "<dir>:<c1>:<c2>" to return specific SHAs;
// unset keys fall through to "" (no merge base).
func (m *MockGit) MergeBase(dir, commit1, commit2 string) (string, error) {
	key := dir + ":" + commit1 + ":" + commit2
	if m.MergeBaseErrors != nil {
		if err, ok := m.MergeBaseErrors[key]; ok {
			return "", err
		}
	}
	if m.MergeBaseResponses != nil {
		if v, ok := m.MergeBaseResponses[key]; ok {
			return v, nil
		}
	}
	return "", nil
}

// GetDefaultBranch mocks getting the default branch, always returns "main"
func (m *MockGit) GetDefaultBranch(uri string) (string, error) {
	return "main", nil
}

// GetCurrentRepo mocks getting current repository
func (m *MockGit) GetCurrentRepo() (string, error) {
	return "", nil
}

// GetRepoInfo mocks getting repository information
func (m *MockGit) GetRepoInfo() (uri, org, repo, branch string, err error) {
	return "", "", "", "", nil
}

// GetRemoteURL mocks getting remote URL
func (m *MockGit) GetRemoteURL(dir string) (string, error) {
	return "git@github.com:test-org/test-repo.git", nil
}

// GetCurrentBranch mocks getting current branch, always returns "main"
func (m *MockGit) GetCurrentBranch(dir string) (string, error) {
	if b, ok := m.CurrentBranches[dir]; ok {
		return b, nil
	}
	return "main", nil
}

// GetStatus mocks getting repository status. Tests can set
// StatusOverride to return a specific Status; otherwise a clean
// default on branch "main" is returned.
func (m *MockGit) GetStatus(dir string) (*git.Status, error) {
	if m.StatusOverride != nil {
		return m.StatusOverride, nil
	}
	return &git.Status{
		Branch: "main",
		Clean:  true,
		Files:  []string{},
		Ahead:  0,
		Behind: 0,
	}, nil
}

// DeleteLocalBranch mocks deleting a local branch. DeleteLocalBranchErr
// injects a failure so tests can distinguish "branch absent" (never
// called) from "branch present but undeletable" (called, errors).
func (m *MockGit) DeleteLocalBranch(dir, branch string) error {
	m.DeletedLocalBranches = append(m.DeletedLocalBranches, branch)
	return m.DeleteLocalBranchErr
}

// HasRemoteBranch mocks checking for a remote branch. Every call is
// recorded so tests can assert the removal path stayed offline.
func (m *MockGit) HasRemoteBranch(dir, branch string) bool {
	m.HasRemoteBranchCalls = append(m.HasRemoteBranchCalls, dir+":"+branch)
	if m.HasRemoteBranchFunc != nil {
		return m.HasRemoteBranchFunc(dir, branch)
	}
	return m.RemoteBranchExists
}

// ListRemoteBranches mocks listing remote branches
func (m *MockGit) ListRemoteBranches(dir string) ([]string, error) {
	return m.RemoteBranches, nil
}

// DeleteRemoteBranch mocks deleting a remote branch
func (m *MockGit) DeleteRemoteBranch(dir, branch string) error {
	m.DeletedRemoteBranches = append(m.DeletedRemoteBranches, branch)
	return nil
}

// RunInDir executes a mocked command in a specific directory
func (m *MockGit) RunInDir(dir string, cmd string, args ...string) (string, error) {
	return m.Runner.RunInDir(dir, cmd, args...)
}

// MatchRules reports no path as ignored by the rules
func (m *MockGit) MatchRules(_ context.Context, worktree string, layers [][]git.RuleFile, paths []git.RulePath) ([]git.RuleMatch, error) {
	return make([]git.RuleMatch, len(paths)), nil
}

// PrecomposesUnicode reports that names are read as they are
func (m *MockGit) PrecomposesUnicode(_ context.Context, dir string) (bool, error) {
	return false, nil
}

// IgnoreFiles reports no ignore files
func (m *MockGit) IgnoreFiles(_ context.Context, dir string) ([]string, error) {
	return nil, nil
}

// Run executes a mocked command
func (m *MockGit) Run(cmd string, args ...string) (string, error) {
	return m.Runner.Run(cmd, args...)
}

// GetConfig mocks getting a git config value
func (m *MockGit) GetConfig(dir, key string) (string, error) {
	return m.Runner.RunInDir(dir, "git", "config", "--get", key)
}

// GetConfigRegex mocks getting git config values matching a regex
func (m *MockGit) GetConfigRegex(dir, pattern string) (map[string]string, error) {
	out, err := m.Runner.RunInDir(dir, "git", "config", "--get-regexp", pattern)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string)
	if out == "" {
		return result, nil
	}
	return result, nil
}

// WorktreeMove mocks moving a worktree
func (m *MockGit) WorktreeMove(basePath, oldPath, newPath string) error {
	m.MovedWorktrees = append(m.MovedWorktrees, oldPath, newPath)
	return nil
}

// RenameBranch mocks renaming a local branch
func (m *MockGit) RenameBranch(dir, oldBranch, newBranch string) error {
	m.RenamedBranches = append(m.RenamedBranches, oldBranch, newBranch)
	return nil
}

// LocalBranchExists mocks checking if a local branch exists
func (m *MockGit) LocalBranchExists(dir, branch string) bool {
	for _, b := range m.LocalBranches {
		if b == branch {
			return true
		}
	}
	return false
}

// RunGitFlowStart mocks running git flow start
func (m *MockGit) RunGitFlowStart(dir, branchType, name, base string) error {
	_, err := m.Runner.RunInDir(dir, "git", git.GitFlowStartArgs(branchType, name, base)...)
	return err
}

// RunGitFlowFinish mocks running git flow finish
func (m *MockGit) RunGitFlowFinish(dir, branchType, name string) error {
	_, err := m.Runner.RunInDir(dir, "git", "flow", branchType, "finish", name)
	return err
}

// NewMockGit creates a new MockGit instance for testing
func NewMockGit() *MockGit {
	return &MockGit{
		Runner: &MockCommandRunner{
			Responses: make(map[string]string),
			Errors:    make(map[string]error),
		},
		CreatedWorktrees: []string{},
	}
}

// BranchExists mocks the error-aware branch probe. BranchExistsErr lets
// tests inject a failed probe.
func (m *MockGit) BranchExists(dir, branch string) (bool, error) {
	if m.BranchExistsErr != nil {
		return false, m.BranchExistsErr
	}
	return m.LocalBranchExists(dir, branch), nil
}
