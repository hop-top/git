package git

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestCreateWorktree_LinkExistingBranch tests linking an existing branch
func TestCreateWorktree_LinkExistingBranch(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// Success case - existing branch links successfully
	err := g.CreateWorktree("/hub", "existing-branch", "/path/to/worktree", "", false, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree existing-branch",
	}, runner.commands)
}

// TestCreateWorktree_CreateNewBranch tests creating a new branch when linking fails
func TestCreateWorktree_CreateNewBranch(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// First call fails (branch doesn't exist), rev-parse confirms it doesn't exist, then create
	runner.errors["/hub:git worktree add /path/to/worktree new-branch"] = fmt.Errorf("branch not found")
	runner.once = map[string]bool{"/hub:git worktree add /path/to/worktree new-branch": true}
	runner.errors["/hub:git rev-parse --verify refs/heads/new-branch"] = fmt.Errorf("not a valid ref")

	err := g.CreateWorktree("/hub", "new-branch", "/path/to/worktree", "HEAD", false, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree new-branch",
		"/hub:git rev-parse --verify refs/heads/new-branch",
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/new-branch",
		"/hub:git rev-parse --verify --quiet HEAD^{commit}",
		"/hub:git branch new-branch HEAD",
		"/hub:git worktree add /path/to/worktree new-branch",
	}, runner.commands)
}

// TestCreateWorktree_CreateNewBranchFromBase tests creating with custom base
func TestCreateWorktree_CreateNewBranchFromBase(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// First call fails, rev-parse confirms branch doesn't exist, then creates with custom base
	runner.errors["/hub:git worktree add /path/to/worktree feature-branch"] = fmt.Errorf("branch not found")
	runner.once = map[string]bool{"/hub:git worktree add /path/to/worktree feature-branch": true}
	runner.errors["/hub:git rev-parse --verify refs/heads/feature-branch"] = fmt.Errorf("not a valid ref")

	err := g.CreateWorktree("/hub", "feature-branch", "/path/to/worktree", "develop", false, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree feature-branch",
		"/hub:git rev-parse --verify refs/heads/feature-branch",
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/feature-branch",
		"/hub:git rev-parse --verify --quiet develop^{commit}",
		"/hub:git branch feature-branch develop",
		"/hub:git worktree add /path/to/worktree feature-branch",
	}, runner.commands)
}

// TestCreateWorktree_ForceCreate tests forcing branch creation
func TestCreateWorktree_ForceCreate(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// With forceCreate=true, should create directly without trying to link
	err := g.CreateWorktree("/hub", "forced-branch", "/path/to/worktree", "HEAD", true, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/forced-branch",
		"/hub:git rev-parse --verify --quiet HEAD^{commit}",
		"/hub:git branch forced-branch HEAD",
		"/hub:git worktree add /path/to/worktree forced-branch",
	}, runner.commands)
}

// TestCreateWorktree_ForceCreateWithoutBase tests forcing creation without base
func TestCreateWorktree_ForceCreateWithoutBase(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	err := g.CreateWorktree("/hub", "forced-branch", "/path/to/worktree", "", true, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/forced-branch",
		"/hub:git rev-parse --verify --quiet HEAD^{commit}",
		"/hub:git branch forced-branch HEAD",
		"/hub:git worktree add /path/to/worktree forced-branch",
	}, runner.commands)
}

// TestCreateWorktree_BothCallsFail tests when both link and create fail
func TestCreateWorktree_BothCallsFail(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// All calls fail: link attempt, rev-parse shows branch doesn't exist, create also fails
	runner.errors["/hub:git branch bad-branch HEAD"] = fmt.Errorf("permission denied")
	runner.errors["/hub:git worktree add /path/to/worktree bad-branch"] = fmt.Errorf("branch not found")
	runner.errors["/hub:git rev-parse --verify refs/heads/bad-branch"] = fmt.Errorf("not a valid ref")
	runner.errors["/hub:git worktree add -b bad-branch /path/to/worktree HEAD"] = fmt.Errorf("permission denied")

	err := g.CreateWorktree("/hub", "bad-branch", "/path/to/worktree", "HEAD", false, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "permission denied")
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree bad-branch",
		"/hub:git rev-parse --verify refs/heads/bad-branch",
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/bad-branch",
		"/hub:git rev-parse --verify --quiet HEAD^{commit}",
		"/hub:git branch bad-branch HEAD",
		"/hub:git for-each-ref --format=%(refname) refs/heads/bad-branch",
		"/hub:git worktree add -b bad-branch /path/to/worktree HEAD",
	}, runner.commands)
}

// TestCreateWorktree_BranchExistsButCheckedOut tests when branch exists but is already checked out
func TestCreateWorktree_BranchExistsButCheckedOut(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// Link fails because branch is checked out in another worktree
	runner.errors["/hub:git worktree add /path/to/worktree my-branch"] = fmt.Errorf("branch 'my-branch' is already checked out")
	// rev-parse succeeds — branch exists, so we should NOT try -b
	// (default mock returns no error)

	err := g.CreateWorktree("/hub", "my-branch", "/path/to/worktree", "HEAD", false, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "already checked out")
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree my-branch",
		"/hub:git rev-parse --verify refs/heads/my-branch",
	}, runner.commands)
}

// TestCreateWorktree_ForceCreateFails tests when forced creation fails
func TestCreateWorktree_ForceCreateFails(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/hub:git branch fail-branch HEAD"] = fmt.Errorf("disk full")
	runner.errors["/hub:git worktree add -b fail-branch /path/to/worktree HEAD"] = fmt.Errorf("disk full")

	err := g.CreateWorktree("/hub", "fail-branch", "/path/to/worktree", "HEAD", true, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "disk full")
	// git worktree add reports what git branch refused.
	assert.Equal(t, []string{
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/fail-branch",
		"/hub:git rev-parse --verify --quiet HEAD^{commit}",
		"/hub:git branch fail-branch HEAD",
		"/hub:git for-each-ref --format=%(refname) refs/heads/fail-branch",
		"/hub:git worktree add -b fail-branch /path/to/worktree HEAD",
	}, runner.commands)
}

// TestCreateWorktree_EmptyParameters tests with empty/invalid parameters
func TestCreateWorktree_EmptyParameters(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// Should still attempt the command even with empty parameters
	// (git will handle validation)
	err := g.CreateWorktree("", "", "", "", false, "")
	assert.NoError(t, err) // Mock doesn't validate parameters
}

// TestCreateWorktree_SetsUpstreamTracking tests that --track flag is used when creating branches
func TestCreateWorktree_SetsUpstreamTracking(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// First call fails (branch doesn't exist), rev-parse confirms it doesn't exist, then create with tracking
	runner.errors["/hub:git worktree add /path/to/worktree main"] = fmt.Errorf("branch not found")
	runner.once = map[string]bool{"/hub:git worktree add /path/to/worktree main": true}
	runner.errors["/hub:git rev-parse --verify refs/heads/main"] = fmt.Errorf("not a valid ref")

	err := g.CreateWorktree("/hub", "main", "/path/to/worktree", "HEAD", false, "origin/main")
	assert.NoError(t, err)
	// --track is a boolean flag; the upstream is the start-point. When
	// trackBranch is set, it supersedes base and is the only one.
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree main",
		"/hub:git rev-parse --verify refs/heads/main",
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/main",
		"/hub:git rev-parse --verify --quiet origin/main^{commit}",
		"/hub:git branch --track main origin/main",
		"/hub:git worktree add /path/to/worktree main",
	}, runner.commands)
}

// TestCreateWorktree_NoTrackingWhenEmpty tests that --track is omitted when trackBranch is empty
func TestCreateWorktree_NoTrackingWhenEmpty(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// First call fails (branch doesn't exist), rev-parse confirms it doesn't exist, then create without tracking
	runner.errors["/hub:git worktree add /path/to/worktree feature"] = fmt.Errorf("branch not found")
	runner.once = map[string]bool{"/hub:git worktree add /path/to/worktree feature": true}
	runner.errors["/hub:git rev-parse --verify refs/heads/feature"] = fmt.Errorf("not a valid ref")

	err := g.CreateWorktree("/hub", "feature", "/path/to/worktree", "develop", false, "")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		`/hub:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hub:git worktree add /path/to/worktree feature",
		"/hub:git rev-parse --verify refs/heads/feature",
		"/hub:git rev-parse --git-common-dir",
		"/hub:git for-each-ref --format=%(refname) refs/heads/feature",
		"/hub:git rev-parse --verify --quiet develop^{commit}",
		"/hub:git branch feature develop",
		"/hub:git worktree add /path/to/worktree feature",
	}, runner.commands)
}

// TestDeleteLocalBranch tests force-deleting a local branch
func TestDeleteLocalBranch(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	err := g.DeleteLocalBranch("/repo", "feature")
	assert.NoError(t, err)
	assert.Contains(t, runner.lastCommand, "branch -D feature")
}

// TestDeleteLocalBranch_Error tests failure when branch doesn't exist
func TestDeleteLocalBranch_Error(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/repo:git branch -D gone"] = fmt.Errorf("branch 'gone' not found")
	err := g.DeleteLocalBranch("/repo", "gone")
	assert.Error(t, err)
}

// TestHasRemoteBranch_Exists tests detecting an existing remote branch
func TestHasRemoteBranch_Exists(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.responses["/repo:git ls-remote --heads origin feature"] = "abc123\trefs/heads/feature"
	assert.True(t, g.HasRemoteBranch("/repo", "feature"))
}

// TestHasRemoteBranch_NotExists tests detecting a missing remote branch
func TestHasRemoteBranch_NotExists(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	// Default empty response means branch doesn't exist
	assert.False(t, g.HasRemoteBranch("/repo", "nope"))
}

// TestDeleteRemoteBranch tests deleting a remote branch
func TestDeleteRemoteBranch(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	err := g.DeleteRemoteBranch("/repo", "feature")
	assert.NoError(t, err)
	assert.Contains(t, runner.lastCommand, "push origin --delete feature")
}

// TestDeleteRemoteBranch_Error tests failure when remote delete fails
func TestDeleteRemoteBranch_Error(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/repo:git push origin --delete feature"] = fmt.Errorf("remote rejected")
	err := g.DeleteRemoteBranch("/repo", "feature")
	assert.Error(t, err)
}

// TestWorktreeRepair tests wrapping git worktree repair
func TestWorktreeRepair(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	err := g.WorktreeRepair("/hopspace")
	assert.NoError(t, err)
	assert.Contains(t, runner.lastCommand, "worktree repair")
	assert.Equal(t, 1, runner.callCount)
}

// TestWorktreeRepair_Error propagates git failures
func TestWorktreeRepair_Error(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/hopspace:git worktree repair"] = fmt.Errorf("repair failed")
	err := g.WorktreeRepair("/hopspace")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "repair failed")
}

// TestWorktreeListPorcelain returns the raw porcelain output
func TestWorktreeListPorcelain(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	expected := "worktree /hopspace/main\nHEAD abc123\nbranch refs/heads/main\n\nworktree /hopspace/feat\nHEAD def456\nbranch refs/heads/feat"
	runner.responses["/hopspace:git worktree list --porcelain"] = expected

	out, err := g.WorktreeListPorcelain("/hopspace")
	assert.NoError(t, err)
	assert.Equal(t, expected, out)
}

// TestWorktreeListPorcelain_Error propagates failures
func TestWorktreeListPorcelain_Error(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/hopspace:git worktree list --porcelain"] = fmt.Errorf("not a git repo")
	_, err := g.WorktreeListPorcelain("/hopspace")
	assert.Error(t, err)
}

// TestWorktreeAdd registers an existing path to an existing branch
func TestWorktreeAdd(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	err := g.WorktreeAdd("/hopspace", "feat", "/hopspace/feat")
	assert.NoError(t, err)
	assert.Equal(t, []string{
		`/hopspace:git config -z --get-regexp ^remote\..*\.fetch$`,
		"/hopspace:git worktree add /hopspace/feat feat",
	}, runner.commands)
}

// TestWorktreeAdd_Error propagates git failures
func TestWorktreeAdd_Error(t *testing.T) {
	runner := &MockRunner{
		responses: make(map[string]string),
		errors:    make(map[string]error),
	}
	g := &Git{Runner: runner}

	runner.errors["/hopspace:git worktree add /hopspace/feat feat"] = fmt.Errorf("path exists")
	err := g.WorktreeAdd("/hopspace", "feat", "/hopspace/feat")
	assert.Error(t, err)
}

// MockRunner is a test helper for mocking git commands
type MockRunner struct {
	responses   map[string]string
	errors      map[string]error
	callCount   int
	lastCommand string
	commands    []string
	// once names the errors that only the first such call returns, as for
	// a link attempt that succeeds once the branch is there.
	once map[string]bool
}

func (m *MockRunner) Run(cmd string, args ...string) (string, error) {
	return m.RunInDir("", cmd, args...)
}

func (m *MockRunner) RunInDir(dir string, cmd string, args ...string) (string, error) {
	m.callCount++

	// Build key for lookups
	key := dir + ":" + cmd + " " + strings.Join(args, " ")
	m.lastCommand = key
	m.commands = append(m.commands, key)

	if err, exists := m.errors[key]; exists {
		if m.once[key] {
			delete(m.errors, key)
		}
		return "", err
	}

	if resp, exists := m.responses[key]; exists {
		return resp, nil
	}

	return "", nil
}

// TestGetStatus_PorcelainPrefixes covers the four porcelain v2 line
// prefixes that signal a non-clean worktree:
//
//	"1" — ordinary change (modified/staged tracked file)
//	"2" — renamed/copied tracked file
//	"u" — unmerged (conflict)
//	"?" — untracked
//
// All four must flip Clean=false and be recorded in Files. The "u"
// case is a regression guard: it was silently dropped before, which
// meant a worktree mid-merge-conflict reported Clean=true and could
// be removed without warning.
func TestGetStatus_PorcelainPrefixes(t *testing.T) {
	cases := []struct {
		name      string
		porcelain string
		wantClean bool
		wantFiles int
	}{
		{
			"clean",
			"# branch.head main\n",
			true, 0,
		},
		{
			"modified tracked file (1)",
			"# branch.head main\n1 .M N... 100644 100644 100644 abc abc README.md\n",
			false, 1,
		},
		{
			"renamed tracked file (2)",
			"# branch.head main\n2 R. N... 100644 100644 100644 abc abc R100 new.go\told.go\n",
			false, 1,
		},
		{
			"unmerged conflict (u)",
			"# branch.head main\nu UU N... 100644 100644 100644 100644 abc def ghi conflict.go\n",
			false, 1,
		},
		{
			"untracked (?)",
			"# branch.head main\n? new.go\n",
			false, 1,
		},
		{
			"mixed — tracked + unmerged + untracked",
			"# branch.head main\n" +
				"1 .M N... 100644 100644 100644 a a tracked.go\n" +
				"u UU N... 100644 100644 100644 100644 a b c conflict.go\n" +
				"? untracked.go\n",
			false, 3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &MockRunner{responses: make(map[string]string), errors: make(map[string]error)}
			runner.responses["/wt:git status --porcelain=v2 --branch"] = tc.porcelain
			g := &Git{Runner: runner}
			s, err := g.GetStatus("/wt")
			assert.NoError(t, err)
			assert.Equal(t, tc.wantClean, s.Clean, "Clean")
			assert.Len(t, s.Files, tc.wantFiles, "Files count")
		})
	}
}

// oldGit is a git before 2.33, which has no `worktree add --reason`.
type oldGit struct{ calls [][]string }

func (o *oldGit) Run(cmd string, args ...string) (string, error) { return o.RunInDir("", cmd, args...) }

func (o *oldGit) RunInDir(_, _ string, args ...string) (string, error) {
	o.calls = append(o.calls, args)
	if slices.Contains(args, "--reason") {
		return "", errors.New("git command failed: exit status 129 (stderr: error: unknown option `reason')")
	}
	return "", nil
}

func TestWorktreeAdd_LockWhereGitCan(t *testing.T) {
	old := &oldGit{}
	if err := WorktreeAdd(old, "why", "/hub", "/x", "b"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"worktree", "add", "--lock", "--reason", "why", "/x", "b"}, {"worktree", "add", "/x", "b"}}
	if !reflect.DeepEqual(old.calls, want) {
		t.Errorf("calls = %q", old.calls)
	}
}
