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

// The guards on the worktree the user is in hold however they came there.
// The shell's $PWD keeps the symlinks and the letter case they used (/var
// for /private/var on macOS), git records a worktree with links resolved,
// and hop.json keeps the spelling the hub was cloned by.
func TestCurrentWorktreeGuards(t *testing.T) {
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
	// An npm that installs one package, which git-hop shares by a link.
	npm := filepath.Join(root, "tools", "npm")
	if err := os.MkdirAll(filepath.Dir(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, npm, "#!/bin/sh\nmkdir -p node_modules/dep\necho x > node_modules/dep/index\n")
	if err := os.Chmod(npm, 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(append([]string{}, e.EnvVars...), "PATH="+filepath.Dir(npm)+":"+os.Getenv("PATH"))

	// run runs git-hop in dir as a shell that came there by that path.
	run := func(dir string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(e.BinPath, args...)
		cmd.Dir, cmd.Env = dir, append(append([]string{}, env...), "PWD="+dir)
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

	seed := e.SeedRepoPath
	e.RunCommand(t, root, "git", "init", "-q", seed)
	for name, content := range map[string]string{
		".gitignore": "node_modules\n", "package.json": "{}\n", "package-lock.json": "{}\n",
	} {
		WriteFile(t, filepath.Join(seed, name), content)
	}
	e.RunCommand(t, seed, "git", "add", "-A")
	e.RunCommand(t, seed, "git", "commit", "-qm", "init")
	e.RunCommand(t, root, "git", "clone", "-q", "--bare", seed, e.BareRepoPath)
	hub := filepath.Join(root, "hub")
	setUp(link, e.BareRepoPath, filepath.Join(link, "hub"))
	setUp(filepath.Join(link, "hub"), "add", "feat")
	feat := filepath.Join(hub, "hops", "feat")
	main := filepath.Join(hub, "hops", "main")
	// A worktree of plain git, which hop.json does not list.
	other := filepath.Join(hub, "hops", "other")
	e.RunCommand(t, hub, "git", "worktree", "add", "-q", "-b", "other", other, "main")
	if data, err := os.ReadFile(filepath.Join(hub, "hop.json")); err != nil ||
		!strings.Contains(string(data), filepath.Join(link, "hub", "hops", "feat")) {
		t.Fatalf("hop.json does not record feat by the link: %v\n%s", err, data)
	}

	// Inside feat by name, in the shared install by the file system.
	shared := filepath.Join(feat, "node_modules", "dep")
	if to, err := filepath.EvalSymlinks(shared); err != nil || strings.HasPrefix(to, feat) {
		t.Fatalf("%s does not lead out of the worktree: %q, %v", shared, to, err)
	}
	// A link from beside the worktrees to a directory below feat.
	shortcut := filepath.Join(hub, "shortcut")
	if err := os.Symlink(filepath.Join(feat, "node_modules"), shortcut); err != nil {
		t.Fatal(err)
	}
	// Each a way into feat.
	inside := map[string]string{
		"by a shortcut into it":                   shortcut,
		"with links resolved, recorded by a link": feat,
		"through the link to the shared install":  shared,
	}
	upper := filepath.Join(root, "HUB", "HOPS", "FEAT")
	if _, err := os.Stat(upper); err == nil { // a file system that ignores case
		inside["typed in another case"] = upper
	}
	for how, cwd := range inside {
		for _, args := range [][]string{{"remove", "feat", "-n"}, {"merge", "feat", "main", "-n"}} {
			if out, code := run(cwd, args...); code == 0 || !strings.Contains(out, "you are currently inside its worktree") {
				t.Errorf("%s: %v: exit %d\n%s", how, args, code, out)
			}
		}
		out, code := run(cwd, "remove", "--merged", "-n")
		if code != 0 || !strings.Contains(out, "Skipping feat: currently inside this worktree") ||
			strings.Contains(out, "Would delete local branch 'feat'") {
			t.Errorf("%s: remove --merged: exit %d\n%s", how, code, out)
		}
		if cwd == shared {
			continue // git there is not in feat, so no branch is inferred
		}
		for _, args := range [][]string{{"merge", "main", "-n"}, {"move", "renamed", "-n"}} {
			if out, code := run(cwd, args...); code != 0 {
				t.Errorf("%s: %v: exit %d\n%s", how, args, code, out)
			}
		}
	}

	out, code := run(filepath.Join(link, "hub", "hops", "other"), "remove", "--merged", "-n")
	if code != 0 || !strings.Contains(out, "Skipping other: currently inside this worktree") ||
		strings.Contains(out, "Would delete local branch 'other'") {
		t.Errorf("recorded resolved, entered by the link: exit %d\n%s", code, out)
	}

	// From elsewhere the removal goes ahead, through a link out of main too.
	out2 := filepath.Join(root, "outside")
	if err := os.Mkdir(out2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out2, filepath.Join(main, "out")); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{main, filepath.Join(main, "out"), filepath.Join(link, "hub")} {
		for want, args := range map[string][]string{
			"Would remove worktree at ":        {"remove", "feat", "-n"},
			"Would merge 'feat' into 'main'":   {"merge", "feat", "main", "-n"},
			"Would delete local branch 'feat'": {"remove", "--merged", "-n"},
		} {
			if out, code := run(cwd, args...); code != 0 || !strings.Contains(out, want) {
				t.Errorf("from %s: %v: exit %d\n%s", cwd, args, code, out)
			}
		}
	}

	// A second checkout of feat is not the worktree recorded for it.
	second := filepath.Join(hub, "second")
	e.RunCommand(t, hub, "git", "worktree", "add", "-q", "-f", second, "feat")
	for _, args := range [][]string{{"merge", "main", "-n"}, {"move", "renamed", "-n"}} {
		if out, code := run(second, args...); code == 0 || !strings.Contains(out, "not inside the worktree for branch 'feat'") {
			t.Errorf("second checkout: %v: exit %d\n%s", args, code, out)
		}
	}
}
