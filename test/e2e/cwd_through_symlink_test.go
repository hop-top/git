//go:build !windows

package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The guards on the worktree the user is in hold however its path is
// spelled. The shell's $PWD goes through the symlinks the user came by
// (/var and /private/var on macOS), git records a worktree with them
// resolved, and hop.json with the spelling the hub was cloned by.
func TestCurrentWorktreeGuards_ThroughSymlink(t *testing.T) {
	t.Parallel()
	e := SetupTestEnv(t)
	root, err := filepath.EvalSymlinks(e.RootDir)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}

	// run runs git-hop in dir as a shell that came there by that path.
	run := func(dir string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(e.BinPath, args...)
		cmd.Dir, cmd.Env = dir, append(append([]string{}, e.EnvVars...), "PWD="+dir)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		_ = cmd.Run()
		return out.String(), cmd.ProcessState.ExitCode()
	}
	setUp := func(dir string, args ...string) {
		t.Helper()
		if out, code := run(dir, args...); code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
	}

	e.RunCommand(t, root, "git", "init", "-q", e.SeedRepoPath)
	e.RunCommand(t, e.SeedRepoPath, "git", "commit", "-qm", "init", "--allow-empty")
	e.RunCommand(t, root, "git", "clone", "-q", "--bare", e.SeedRepoPath, e.BareRepoPath)
	setUp(link, e.BareRepoPath, filepath.Join(link, "hub"))
	setUp(filepath.Join(link, "hub"), "add", "feat")
	// A worktree of plain git, which hop.json does not list.
	e.RunCommand(t, filepath.Join(root, "hub"), "git", "worktree", "add", "-q", "-b", "other",
		filepath.Join(root, "hub", "hops", "other"), "main")
	if data, err := os.ReadFile(filepath.Join(root, "hub", "hop.json")); err != nil ||
		!strings.Contains(string(data), filepath.Join(link, "hub", "hops", "feat")) {
		t.Fatalf("hop.json does not record feat by the link: %v\n%s", err, data)
	}

	for _, tc := range []struct {
		name, cwd, branch string
	}{
		{"recorded by the link, entered resolved", filepath.Join(root, "hub", "hops", "feat"), "feat"},
		{"recorded resolved, entered by the link", filepath.Join(link, "hub", "hops", "other"), "other"},
	} {
		out, code := run(tc.cwd, "remove", "--merged", "-n")
		if code != 0 || !strings.Contains(out, "Skipping "+tc.branch+": currently inside this worktree") ||
			strings.Contains(out, "Would delete local branch '"+tc.branch+"'") {
			t.Errorf("remove --merged, %s: exit %d\n%s", tc.name, code, out)
		}
	}

	feat := filepath.Join(root, "hub", "hops", "feat")
	for _, args := range [][]string{{"remove", "feat", "-n"}, {"merge", "feat", "main", "-n"}} {
		out, code := run(feat, args...)
		if code == 0 || !strings.Contains(out, "you are currently inside its worktree") {
			t.Errorf("%v: exit %d\n%s", args, code, out)
		}
	}
}
