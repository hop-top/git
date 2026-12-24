//go:build !windows

package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests cut `git hop add` off at a chosen stage. Every stage is made to
// block in a program git-hop runs (git's smudge filter, npm, a hook) or on a
// FIFO it reads, which says that it is there by creating a file; nothing
// waits for a time to pass.

// blockScript is sourced by the stand-ins: `block <stage>` blocks when that
// is the stage under test.
const blockScript = `block() {
  [ "$BLOCK_AT" = "$1" ] || return 0
  : > "$SYNC/at"
  while [ ! -e "$SYNC/go" ]; do sleep 0.02; done
}
`

type cutOff struct {
	*TestEnv
	t                *testing.T
	sync, main, tree string
}

func newCutOff(t *testing.T) *cutOff {
	t.Helper()
	e := SetupTestEnv(t)
	root, err := filepath.EvalSymlinks(e.RootDir)
	if err != nil {
		t.Fatal(err)
	}
	e.HubPath = filepath.Join(root, "hub")
	c := &cutOff{TestEnv: e, t: t, sync: filepath.Join(root, "sync"),
		main: filepath.Join(root, "hub", "hops", "main"), tree: filepath.Join(root, "hub", "hops", "x")}
	tools := filepath.Join(root, "tools")
	for _, dir := range []string{c.sync, tools} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := func(path, body string) {
		WriteFile(t, path, "#!/bin/sh\n. "+tools+"/block.sh\n"+body)
		if err := os.Chmod(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	WriteFile(t, filepath.Join(tools, "block.sh"), blockScript)
	script(filepath.Join(tools, "smudge"), "block checkout\nexec cat\n")
	script(filepath.Join(tools, "npm"), "mkdir -p node_modules/half\nblock npm\nmkdir node_modules/whole\necho x > node_modules/whole/x\n")
	c.EnvVars = append(c.EnvVars, "SYNC="+c.sync, "XDG_CACHE_HOME="+filepath.Join(root, ".cache"), "PATH="+tools+":"+os.Getenv("PATH"))

	seed := c.SeedRepoPath
	if err := os.MkdirAll(filepath.Join(seed, ".git-hop", "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"a.txt": "a\n", "slow.txt": "slow\n", "z.txt": "z\n",
		".gitattributes": "slow.txt filter=slow\n",
		".gitignore":     "node_modules\ncache/\nlocal\n",
		"package.json":   `{"name":"x"}`, "package-lock.json": `{"lockfileVersion":3}`,
	} {
		WriteFile(t, filepath.Join(seed, name), content)
	}
	script(filepath.Join(seed, ".git-hop", "hooks", "post-worktree-add"),
		"echo $$ > \"$SYNC/hook-pid\"\n[ -z \"$DAEMON\" ] || { (while [ ! -e \"$SYNC/stop\" ]; do sleep 0.05; done) >/dev/null 2>&1 & }\n"+
			"cd \"$GIT_HOP_WORKTREE_PATH\"\necho \"$GIT_HOP_BRANCH\" >> \"$SYNC/hooks\"\necho made > by-hook.txt\nblock hook\n")
	c.RunCommand(t, seed, "git", "init", "-q")
	c.RunCommand(t, seed, "git", "add", "-A")
	c.RunCommand(t, seed, "git", "commit", "-qm", "init")
	c.RunCommand(t, root, "git", "clone", "-q", "--bare", seed, c.BareRepoPath)
	c.RunGitHop(t, root, c.BareRepoPath, c.HubPath)
	// From here on: the smudge filter of the checkouts, and a lock file no
	// shared install is for.
	c.RunCommand(t, root, "git", "config", "--global", "filter.slow.smudge", filepath.Join(tools, "smudge"))
	WriteFile(t, filepath.Join(c.main, "package-lock.json"), `{"lockfileVersion":3,"n":2}`)
	c.RunCommand(t, c.main, "git", "commit", "-qam", "lock")
	for name, content := range map[string]string{"local": "mine\n", "cache/a": "a\n", "cache/z": "z\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(c.main, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		WriteFile(t, filepath.Join(c.main, name), content)
	}
	return c
}

// start runs git-hop, in a process group of its own, until the stage it
// blocks at says it is there.
func (c *cutOff) start(stage, dir string, args ...string) *exec.Cmd {
	c.t.Helper()
	cmd := exec.Command(c.BinPath, args...)
	cmd.Dir, cmd.Env = dir, append(append([]string{}, c.EnvVars...), "BLOCK_AT="+stage)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	log, err := os.Create(filepath.Join(c.RootDir, "cut.log"))
	if err != nil {
		c.t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	c.until(stage+" reached", func() bool { return exists(filepath.Join(c.sync, "at")) })
	return cmd
}

func (c *cutOff) until(what string, done func() bool) {
	c.t.Helper()
	for end := time.Now().Add(time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			log, _ := os.ReadFile(filepath.Join(c.RootDir, "cut.log"))
			c.t.Fatalf("not %s after a minute:\n%s", what, log)
		}
	}
}

// cut signals cmd, with all it started when group, as Ctrl-C does, and
// returns the status a shell gives it.
func (c *cutOff) cut(cmd *exec.Cmd, sig syscall.Signal, group bool) int {
	c.t.Helper()
	pid := cmd.Process.Pid
	if group {
		pid = -pid
	}
	if err := syscall.Kill(pid, sig); err != nil {
		c.t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) {
		c.t.Fatalf("err = %v, want an exit status", err)
	}
	status := exit.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

func (c *cutOff) entry() map[string]any {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(c.HubPath, "hop.json"))
	if err != nil {
		c.t.Fatal(err)
	}
	var hub struct{ Branches map[string]map[string]any }
	if err := json.Unmarshal(data, &hub); err != nil {
		c.t.Fatal(err)
	}
	return hub.Branches["x"]
}

// editHopJSON changes the branches of hop.json.
func (c *cutOff) editHopJSON(edit func(branches map[string]any)) {
	c.t.Helper()
	path := filepath.Join(c.HubPath, "hop.json")
	var hub map[string]any
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &hub) != nil {
		c.t.Fatal(err, string(data))
	}
	edit(hub["branches"].(map[string]any))
	if data, err = json.Marshal(hub); err != nil {
		c.t.Fatal(err)
	}
	WriteFile(c.t, path, string(data))
}

// wantComplete checks that x has everything add gives a worktree.
func (c *cutOff) wantComplete() {
	c.t.Helper()
	for name, want := range map[string]string{"a.txt": "a\n", "slow.txt": "slow\n", "z.txt": "z\n",
		"local": "mine\n", "cache/a": "a\n", "cache/z": "z\n", "node_modules/whole/x": "x\n", "by-hook.txt": "made\n"} {
		if got, err := os.ReadFile(filepath.Join(c.tree, name)); err != nil || string(got) != want {
			c.t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if c.entry() == nil {
		c.t.Error("hop.json has no entry for x")
	}
	if to, err := os.Readlink(filepath.Join(c.HubPath, "current")); err != nil || filepath.Base(to) != "x" {
		c.t.Errorf("current -> %q, %v", to, err)
	}
	if out := c.RunCommand(c.t, c.HubPath, "git", "worktree", "list", "--porcelain"); strings.Contains(out, "locked") {
		c.t.Errorf("a worktree is still locked:\n%s", out)
	}
	// main's own install is for the lock file it had before.
	_, errOut, _ := c.RunCommandWithExit(c.t, c.main, c.BinPath, "doctor")
	for line := range strings.Lines(errOut) {
		if strings.Contains(line, "hops/x") || strings.HasPrefix(line, "error:   x: ") || strings.Contains(line, "- x: ") {
			c.t.Errorf("doctor: %s", line)
		}
	}
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func TestAdd_CutOffIsFinishedByTheNextAdd(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		signal      syscall.Signal
	}{
		{"checkout killed", "checkout", syscall.SIGKILL},
		{"install on Ctrl-C", "npm", syscall.SIGINT},
		{"install killed", "npm", syscall.SIGKILL},
		{"hook on Ctrl-C", "hook", syscall.SIGINT},
		{"hook terminated", "hook", syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCutOff(t)
			c.RunCommand(t, c.main, "git", "switch", "-q", "-c", "dev")
			cmd := c.start(tc.stage, c.main, "add", "x", "--task", "T-1")
			if got, want := c.cut(cmd, tc.signal, true), 128+int(tc.signal); got != want {
				t.Errorf("exit status %d, want %d", got, want)
			}
			if c.entry() != nil {
				t.Error("hop.json records the unfinished worktree")
			}
			WriteFile(t, filepath.Join(c.tree, "mine.txt"), "mine\n")
			WriteFile(t, filepath.Join(c.tree, "a.txt"), "edited\n")

			_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "doctor", "--fix")
			if code != 1 || !strings.Contains(errOut, "run 'git hop add x' again to finish it") {
				t.Errorf("doctor --fix: exit %d\n%s", code, errOut)
			}
			out, _, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x", "-n")
			if code != 0 || !strings.Contains(out, "Would finish the worktree an interrupted add left") {
				t.Errorf("dry run: exit %d\n%s", code, out)
			}

			c.RunGitHop(t, c.main, "add", "x", "--task", "T-1")
			for name, want := range map[string]string{"mine.txt": "mine\n", "a.txt": "edited\n"} {
				if got, err := os.ReadFile(filepath.Join(c.tree, name)); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v: the user's file is not kept", name, got, err)
				}
			}
			WriteFile(t, filepath.Join(c.tree, "a.txt"), "a\n")
			c.wantComplete()
			if e := c.entry(); e["base"] != "dev" || e["task"] != "T-1" {
				t.Errorf("entry = %v, want base dev and task T-1", e)
			}
			if _, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x"); code != 1 || !strings.Contains(errOut, "already exists") {
				t.Errorf("a finished worktree is added again: exit %d\n%s", code, errOut)
			}
		})
	}
}

// Ctrl-C during the checkout: git takes the worktree away itself.
func TestAdd_CheckoutInterrupted(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	if got := c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGINT, true); got != 130 {
		t.Errorf("exit status %d, want 130", got)
	}
	c.until("removed by git", func() bool { return !exists(c.tree) })
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// An ignored folder cut off half way through its copy is copied whole by the
// next add, which leaves alone what it finds.
func TestAdd_CopyCutOff(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	fifo := filepath.Join(c.main, "cache", "m")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(c.BinPath, "add", "x")
	cmd.Dir, cmd.Env = c.main, c.EnvVars
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	var writer *os.File
	c.until("copying", func() bool { // a writer can open it once a reader has
		fd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			writer = os.NewFile(uintptr(fd), fifo)
		}
		return err == nil
	})
	defer writer.Close()
	c.cut(cmd, syscall.SIGKILL, false)
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(c.tree, "cache")) {
		t.Error("half of cache/ is in the worktree")
	}
	if left, _ := filepath.Glob(filepath.Join(c.tree, ".git-hop-copy-*")); len(left) != 1 {
		t.Errorf("staged in the worktree, on its own volume: %v", left)
	}
	if out := c.RunCommand(t, c.tree, "git", "status", "--porcelain"); out != "" {
		t.Errorf("git status shows what was cut off:\n%s", out)
	}
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
	if left, _ := filepath.Glob(filepath.Join(c.tree, ".git-hop-copy-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// The command an add waits for may outlive it (kill <pid>), and counts as the
// add running. A daemon that command left behind does not.
func TestAdd_RefusedWhileAnotherRuns(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.EnvVars = append(c.EnvVars, "DAEMON=1")
	t.Cleanup(func() { WriteFile(t, filepath.Join(c.sync, "stop"), "") })
	cmd := c.start("hook", c.main, "add", "x")
	refused := func(when, want string) {
		t.Helper()
		for _, args := range [][]string{{"add", "x"}, {"add", "x", "-n"}} {
			_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, args...)
			if code != 1 || !strings.Contains(errOut, "another 'git hop add' is still working on it") || !strings.Contains(errOut, want) {
				t.Errorf("%v %s: exit %d, want %q\n%s", args, when, code, want, errOut)
			}
		}
	}
	refused("while the add runs", "hops/x")
	_, errOut, _ := c.RunCommandWithExit(t, c.main, c.BinPath, "repair", "--force-dirty")
	if c.entry() != nil || !strings.Contains(errOut, "'git hop add' is still working on the worktree at") {
		t.Errorf("repair while the add runs: entry %v\n%s", c.entry(), errOut)
	}
	if got := c.cut(cmd, syscall.SIGTERM, false); got != 143 {
		t.Errorf("exit status %d, want 143", got)
	}
	data, err := os.ReadFile(filepath.Join(c.sync, "hook-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid := strings.TrimSpace(string(data))
	refused("while its hook runs", "its command 'post-worktree-add' (process "+pid+") has not ended; wait for it, or end it with 'kill "+pid+"'")
	c.RunCommand(t, c.main, "kill", pid)
	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	c.until("hook ended", func() bool { return errors.Is(syscall.Kill(n, 0), syscall.ESRCH) })
	if err := syscall.Kill(-cmd.Process.Pid, 0); err != nil {
		t.Errorf("the daemon is not running: %v", err)
	}
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// Where the add cannot be locked it warns once and goes on, and what it left
// is finished all the same.
func TestAdd_WithoutALock(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	state := filepath.Join(c.StateHome, "git-hop")
	if err := os.RemoveAll(filepath.Join(state, "adds")); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, filepath.Join(state, "adds"), "in the way")
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	if out := c.RunGitHopCombined(t, c.main, "add", "x"); strings.Count(out, "warning: cannot lock ") != 1 {
		t.Errorf("want one warning:\n%s", out)
	}
	c.wantComplete()
}

// A refused add leaves the mark for the one that can finish the worktree.
func TestAdd_RefusedKeepsItUnfinished(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	c.RunCommand(t, c.tree, "git", "switch", "-q", "-c", "y")
	for _, args := range [][]string{{"add", "x"}, {"add", "x", "-n"}} {
		_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, args...)
		if code != 1 || !strings.Contains(errOut, "unfinished, and it is on 'y' now") {
			t.Errorf("%v: exit %d\n%s", args, code, errOut)
		}
	}
	c.RunCommand(t, c.tree, "git", "switch", "-q", "x")
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// repair does not pass an unfinished worktree off as done; one that was
// recorded all the same is reported by doctor and finished by add.
func TestRepair_LeavesUnfinishedWorktree(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	const want = "run 'git hop add x' again to finish it"
	if _, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "repair", "--force-dirty"); code != 0 || !strings.Contains(errOut, want) {
		t.Errorf("repair: exit %d\n%s", code, errOut)
	}
	if c.entry() != nil {
		t.Error("repair recorded the unfinished worktree")
	}
	c.editHopJSON(func(branches map[string]any) {
		branches["x"] = map[string]any{"path": c.tree, "hopspaceBranch": "x", "exists": true}
	})
	if _, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "doctor"); code != 1 || !strings.Contains(errOut, want) {
		t.Errorf("doctor: exit %d\n%s", code, errOut)
	}
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// After a killed checkout, staging a file makes an index: what it lacks is
// not taken for deleted.
func TestAdd_KilledCheckoutWithAnIndex(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGKILL, true)
	gitDir := strings.TrimSpace(c.RunCommand(t, c.tree, "git", "rev-parse", "--absolute-git-dir"))
	if err := os.Remove(filepath.Join(gitDir, "index.lock")); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, filepath.Join(c.tree, "mine.txt"), "mine\n")
	c.RunCommand(t, c.tree, "git", "add", "mine.txt")
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
	if out := c.RunCommand(t, c.tree, "git", "status", "--porcelain"); out != "A  mine.txt\n?? by-hook.txt\n" {
		t.Errorf("status:\n%s", out)
	}
}

// Tracked files deleted from an unfinished worktree are the user's doing:
// they stay deleted, and are named.
func TestAdd_FinishNamesMissingFiles(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	if err := os.Remove(filepath.Join(c.tree, "z.txt")); err != nil {
		t.Fatal(err)
	}
	if out := c.RunGitHopCombined(t, c.main, "add", "x"); !strings.Contains(out, "tracked files are missing from the worktree, and stay so: z.txt\n") {
		t.Errorf("no warning:\n%s", out)
	}
	if exists(filepath.Join(c.tree, "z.txt")) {
		t.Error("z.txt is back")
	}
}

// A .env that cannot be moved to the trash is not written over.
func TestAdd_FinishKeepsEnvItCannotMove(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	WriteFile(t, filepath.Join(c.RootDir, "tools", "docker"),
		"#!/bin/sh\ncase \"$*\" in *--services*) echo web;; *--volumes*) ;; *) echo 'services: {web: {image: x}}';; esac\n")
	if err := os.Chmod(filepath.Join(c.RootDir, "tools", "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, filepath.Join(c.main, "compose.yml"), "services:\n  web:\n    image: x\n")
	c.RunCommand(t, c.main, "git", "add", "compose.yml")
	c.RunCommand(t, c.main, "git", "commit", "-qm", "compose")
	c.cut(c.start("hook", c.main, "add", "x"), syscall.SIGKILL, true)
	env := filepath.Join(c.tree, ".env")
	was, err := os.ReadFile(env)
	if err != nil {
		t.Fatal(err)
	}
	mine := strings.Replace(string(was), "HOP_PORT_WEB=", "HOP_PORT_WEB=9", 1)
	if mine == string(was) {
		t.Fatalf(".env has no port to edit:\n%s", was)
	}
	WriteFile(t, env, mine)
	backups := filepath.Join(c.DataHome, "backups")
	if err := os.RemoveAll(backups); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, backups, "in the way")
	if out := c.RunGitHopCombined(t, c.main, "add", "x"); !strings.Contains(out, "so the environment is not set up") {
		t.Errorf("no warning:\n%s", out)
	}
	if got, err := os.ReadFile(env); err != nil || string(got) != mine {
		t.Errorf(".env = %q, %v; want %q", got, err, mine)
	}
	c.wantComplete()
}

// An unfinished worktree can be dropped instead, and the mark goes with it: a
// worktree made with plain git at the same path is not taken for one.
func TestRemove_UnfinishedWorktree(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"checkout", "npm"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			c := newCutOff(t)
			c.cut(c.start(stage, c.main, "add", "x"), syscall.SIGKILL, true)
			args := []string{"remove", "x", "--no-prompt"}
			if stage == "checkout" {
				args = append(args, "--no-verify") // files are missing
			}
			c.RunGitHop(t, c.main, append(args, "-n")...)
			c.RunGitHop(t, c.main, args...)
			if exists(c.tree) {
				t.Error("the worktree is still there")
			}
			c.RunCommand(t, c.HubPath, "git", "worktree", "add", "-q", c.tree, "-b", "x")
			_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x")
			if code != 1 || !strings.Contains(errOut, "already exists") {
				t.Errorf("exit %d\n%s", code, errOut)
			}
		})
	}
}

// A killed checkout whose folder the user deleted is pruned as any other.
func TestPrune_KilledCheckoutDeleted(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGKILL, true)
	if err := os.RemoveAll(c.tree); err != nil {
		t.Fatal(err)
	}
	c.RunGitHop(t, c.main, "prune")
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// --from is held to on the unfinished worktree too.
func TestAdd_FinishWithFrom(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGINT, true)
	c.RunCommand(t, c.main, "git", "commit", "-q", "--allow-empty", "-m", "more")
	for _, args := range [][]string{{"add", "x", "--from", "main"}, {"add", "x", "--from", "main", "-n"}} {
		_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, args...)
		if code != 1 || !strings.Contains(errOut, "omit --from to finish it as it is") {
			t.Errorf("%v: exit %d\n%s", args, code, errOut)
		}
	}
	// From inside it: it is not its own base.
	c.RunGitHop(t, c.tree, "add", "x")
	c.wantComplete()
	if e := c.entry(); e["base"] != nil {
		t.Errorf("entry = %v, want no base", e)
	}
}

// remove makes the default branch's worktree again when 'current' pointed at
// the one removed. Cut off there, the removal itself is all recorded, and
// add finishes the worktree. Its result is printed before it ends as the signal
// would have it, whether or not the signal reached the hook too.
func TestRemove_CutOffRecreatingDefault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		signal syscall.Signal
		group  bool
	}{{"Ctrl-C", syscall.SIGINT, true}, {"kill", syscall.SIGTERM, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testRemoveCutOff(t, tc.signal, tc.group)
		})
	}
}

func testRemoveCutOff(t *testing.T, sig syscall.Signal, group bool) {
	c := newCutOff(t)
	events := filepath.Join(c.RootDir, "events.jsonl")
	c.RunCommand(t, c.main, "git", "config", "--global", "hop.events.sink", "jsonl")
	c.RunCommand(t, c.main, "git", "config", "--global", "hop.events.path", events)
	c.RunGitHop(t, c.main, "add", "x")
	c.RunCommand(t, c.HubPath, "git", "worktree", "remove", "--force", c.main)
	c.editHopJSON(func(branches map[string]any) { delete(branches, "main") })

	cmd := c.start("hook", c.HubPath, "remove", "x", "--no-prompt", "--force", "--no-verify", "--json")
	if got, want := c.cut(cmd, sig, group), 128+int(sig); got != want {
		t.Errorf("exit status %d, want %d", got, want)
	}
	if recs := c.removed(); len(recs) != 1 || recs[0].Branch != "x" || !recs[0].Removed {
		t.Errorf("result = %+v", recs)
	}
	if exists(filepath.Join(c.HubPath, "current")) {
		t.Error("current dangles")
	}
	if c.entry() != nil {
		t.Error("hop.json still records x")
	}
	data, err := os.ReadFile(events)
	if err != nil || !bytes.Contains(data, []byte(`"topic":"git.runtime.worktree.removed"`)) {
		t.Errorf("no worktree.removed event (%v):\n%s", err, data)
	}
	roots, err := os.ReadFile(filepath.Join(c.RootDir, ".cache", "git-hop", "worktree-roots"))
	if err != nil || strings.Contains(string(roots), c.tree) {
		t.Errorf("roots cache (%v) still has %s:\n%s", err, c.tree, roots)
	}

	c.RunGitHop(t, c.HubPath, "add", "main")
	if got, err := os.ReadFile(filepath.Join(c.main, "slow.txt")); err != nil || string(got) != "slow\n" {
		t.Errorf("main: slow.txt = %q, %v", got, err)
	}
}

type removedRecord struct {
	Branch  string
	Removed bool
	Reason  string
}

// removed is the result, under --json, of the remove that was cut off.
func (c *cutOff) removed() []removedRecord {
	c.t.Helper()
	log, err := os.ReadFile(filepath.Join(c.RootDir, "cut.log"))
	if err != nil {
		c.t.Fatal(err)
	}
	// stderr is in it too; the result is the array.
	var recs []removedRecord
	from, to := bytes.Index(log, []byte("[\n")), bytes.LastIndexByte(log, ']')
	if from < 0 || to < from || json.Unmarshal(log[from:to+1], &recs) != nil {
		c.t.Errorf("no result:\n%s", log)
	}
	return recs
}

// Cut off there, --merged removes no more and says so for each it leaves.
func TestRemoveMerged_CutOffRecreatingDefault(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	for _, branch := range []string{"x", "y", "w"} { // current points at w, the first to go
		c.RunGitHop(t, c.main, "add", branch)
	}
	c.RunCommand(t, c.HubPath, "git", "worktree", "remove", "--force", c.main)
	c.editHopJSON(func(branches map[string]any) { delete(branches, "main") })
	for _, branch := range []string{"w", "x", "y"} {
		if err := os.Remove(filepath.Join(c.HubPath, "hops", branch, "by-hook.txt")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	cmd := c.start("hook", c.HubPath, "remove", "--merged", "--no-prompt", "--json")
	if got := c.cut(cmd, syscall.SIGINT, true); got != 130 {
		t.Errorf("exit status %d, want 130", got)
	}
	recs := c.removed()
	if len(recs) != 3 {
		t.Fatalf("result = %+v, want three records", recs)
	}
	for i, want := range []removedRecord{{"w", true, ""}, {"x", false, "interrupted"}, {"y", false, "interrupted"}} {
		if there := exists(filepath.Join(c.HubPath, "hops", want.Branch)); recs[i] != want || there == want.Removed {
			t.Errorf("%+v, want %+v; its worktree is there: %v", recs[i], want, there)
		}
	}
}

// --merged leaves a worktree that is not finished, however merged its branch
// looks.
func TestRemoveMerged_LeavesUnfinished(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	c.RunGitHop(t, c.main, "remove", "--merged", "--no-prompt")
	if !exists(c.tree) {
		t.Error("the worktree is gone")
	}
}
