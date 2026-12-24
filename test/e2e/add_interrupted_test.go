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
	cmd := c.launch(stage, "cut.log", dir, args...)
	c.until(stage+" reached", func() bool { return exists(filepath.Join(c.sync, "at")) })
	return cmd
}

func (c *cutOff) launch(stage, logName, dir string, args ...string) *exec.Cmd {
	c.t.Helper()
	cmd := exec.Command(c.BinPath, args...)
	cmd.Dir, cmd.Env = dir, append(append([]string{}, c.EnvVars...), "BLOCK_AT="+stage)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	log, err := os.Create(filepath.Join(c.RootDir, logName))
	if err != nil {
		c.t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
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
// returns the status a shell gives it. A signalled group is then over: what
// git-hop started dies on its own time, after git-hop has been waited for.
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
	if group {
		c.groupOver(cmd)
	}
	status := exit.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

// groupOver waits for the processes of cmd's group to end, git among them:
// until then git may still hold, write or remove the worktree.
func (c *cutOff) groupOver(cmd *exec.Cmd) {
	c.t.Helper()
	c.until("over", func() bool {
		out, err := exec.Command("ps", "-A", "-o", "pgid=,stat=").Output()
		if err != nil {
			c.t.Fatal(err)
		}
		for line := range strings.Lines(string(out)) {
			if f := strings.Fields(line); len(f) == 2 && f[0] == strconv.Itoa(cmd.Process.Pid) && !strings.HasPrefix(f[1], "Z") {
				return false
			}
		}
		return true
	})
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

// withDocker gives the project a compose file, and git-hop a docker that reads
// it, so that every worktree gets a .env.
func (c *cutOff) withDocker() {
	t := c.t
	t.Helper()
	WriteFile(t, filepath.Join(c.RootDir, "tools", "docker"),
		"#!/bin/sh\ncase \"$*\" in *--services*) echo web;; *--volumes*) ;; *) echo 'services: {web: {image: x}}';; esac\n")
	if err := os.Chmod(filepath.Join(c.RootDir, "tools", "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	WriteFile(t, filepath.Join(c.main, "compose.yml"), "services:\n  web:\n    image: x\n")
	c.RunCommand(t, c.main, "git", "add", "compose.yml")
	c.RunCommand(t, c.main, "git", "commit", "-qm", "compose")
}

// blockPostCheckout gives the hub a git post-checkout hook to block in.
func (c *cutOff) blockPostCheckout() {
	c.t.Helper()
	hook := filepath.Join(c.HubPath, "hooks", "post-checkout")
	WriteFile(c.t, hook, "#!/bin/sh\n. "+filepath.Join(c.RootDir, "tools", "block.sh")+"\nblock post-checkout\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		c.t.Fatal(err)
	}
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

// An add that waits for another run making the same shared install is under
// way to doctor, and cut off there it is finished like any other.
func TestAdd_CutOffWaitingForAnInstall(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	other := c.start("npm", c.main, "add", "other")
	waiting := c.launch("", "waiting.log", c.main, "add", "x")
	c.until("waiting", func() bool {
		log, _ := os.ReadFile(filepath.Join(c.RootDir, "waiting.log"))
		return bytes.Contains(log, []byte("Waiting for "))
	})
	_, errOut, _ := c.RunCommandWithExit(t, c.main, c.BinPath, "doctor")
	for _, path := range []string{c.tree, filepath.Join(filepath.Dir(c.tree), "other")} {
		if !strings.Contains(errOut, "warning: 'git hop add' is still working on the worktree at "+path+"\n") {
			t.Errorf("doctor does not say that %s is being added:\n%s", path, errOut)
		}
	}
	if strings.Contains(errOut, "orphaned") || strings.Contains(errOut, "unfinished") {
		t.Errorf("doctor:\n%s", errOut)
	}
	if got := c.cut(waiting, syscall.SIGINT, true); got != 130 {
		t.Errorf("exit status %d, want 130", got)
	}
	if _, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "doctor"); code != 1 || !strings.Contains(errOut, "run 'git hop add x' again to finish it") {
		t.Errorf("doctor, once cut off: exit %d\n%s", code, errOut)
	}
	WriteFile(t, filepath.Join(c.sync, "go"), "")
	if err := other.Wait(); err != nil {
		t.Errorf("the other add: %v", err)
	}
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// Ctrl-C during the checkout: git takes the worktree away itself.
func TestAdd_CheckoutInterrupted(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	if got := c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGINT, true); got != 130 {
		t.Errorf("exit status %d, want 130", got)
	}
	if exists(c.tree) {
		t.Error("git left the worktree")
	}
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
	c.RunGitHop(t, c.main, "add", "x", "--no-copy-ignored")
	if left, _ := filepath.Glob(filepath.Join(c.tree, ".git-hop-copy-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

// A second add, or a repair, keeps off a worktree while the add runs.
func TestAdd_RefusedWhileAnotherRuns(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	cmd := c.start("hook", c.main, "add", "x")
	for _, args := range [][]string{{"add", "x"}, {"add", "x", "-n"}} {
		_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, args...)
		if code != 1 || !strings.Contains(errOut, "another 'git hop add' is still working on it") {
			t.Errorf("%v: exit %d\n%s", args, code, errOut)
		}
	}
	_, errOut, _ := c.RunCommandWithExit(t, c.main, c.BinPath, "repair", "--force-dirty")
	if c.entry() != nil || !strings.Contains(errOut, "'git hop add' is still working on the worktree at") {
		t.Errorf("repair: entry %v\n%s", c.entry(), errOut)
	}
	_, errOut, _ = c.RunCommandWithExit(t, c.main, c.BinPath, "doctor", "--fix")
	if !strings.Contains(errOut, "warning: 'git hop add' is still working on the worktree at") || strings.Contains(errOut, "orphaned") {
		t.Errorf("doctor:\n%s", errOut)
	}
	c.editHopJSON(func(branches map[string]any) {
		branches["x"] = map[string]any{"path": c.tree, "hopspaceBranch": "x", "exists": true}
	})
	out, _, _ := c.RunCommandWithExit(t, c.main, c.BinPath, "doctor", "--json")
	var recs []struct{ Kind, Check, Subject string }
	if err := json.Unmarshal([]byte(out), &recs); err != nil {
		t.Fatal(err, out)
	}
	for _, rec := range recs {
		if rec.Check == "worktrees" && rec.Kind != "warning" {
			t.Errorf("doctor, once recorded: %+v", rec)
		}
	}
	c.editHopJSON(func(branches map[string]any) { delete(branches, "x") })
	if got := c.cut(cmd, syscall.SIGTERM, true); got != 143 {
		t.Errorf("exit status %d, want 143", got)
	}
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// Killed alone, git-hop leaves git checking out, and git deletes the worktree
// in the end: nothing is to be finished in it until then.
func TestAdd_RefusedWhileGitChecksOut(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"checkout", "post-checkout"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			testRefusedWhileGit(t, stage)
		})
	}
}

func testRefusedWhileGit(t *testing.T, stage string) {
	c := newCutOff(t)
	c.blockPostCheckout()
	cmd := c.start(stage, c.main, "add", "x")
	c.cut(cmd, syscall.SIGKILL, false)
	_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x")
	if code != 1 || !strings.Contains(errOut, "git is still checking out") {
		t.Errorf("exit %d\n%s", code, errOut)
	}
	WriteFile(t, filepath.Join(c.sync, "go"), "")
	c.groupOver(cmd)
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// The git that `git worktree add` runs to write the files may outlive it too.
func TestAdd_RefusedWhileGitWritesFiles(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	cmd := c.start("checkout", c.main, "add", "x")
	c.cut(cmd, syscall.SIGKILL, false)
	out, err := exec.Command("ps", "-A", "-ww", "-o", "pid=,pgid=,args=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) > 2 && f[1] == strconv.Itoa(cmd.Process.Pid) && strings.Contains(line, " worktree add ") {
			c.RunCommand(t, c.main, "kill", "-9", f[0])
		}
	}
	lock := filepath.Join(c.HubPath, "worktrees", "x", "index.lock")
	_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x")
	if code != 1 || !strings.Contains(errOut, "git is still checking out") || !exists(lock) {
		t.Errorf("exit %d, index.lock there: %v\n%s", code, exists(lock), errOut)
	}
	WriteFile(t, filepath.Join(c.sync, "go"), "")
	c.groupOver(cmd)
	c.RunGitHop(t, c.main, "add", "x")
	c.wantComplete()
}

// leave cuts an add of x off in its checkout and puts files in the folder that
// git, which has removed its own record of it, then left behind.
func (c *cutOff) leave(files map[string]string) {
	c.t.Helper()
	c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGINT, true)
	if exists(c.tree) {
		c.t.Fatal("git left the worktree")
	}
	c.fill(files)
}

func (c *cutOff) fill(files map[string]string) {
	c.t.Helper()
	if err := os.MkdirAll(filepath.Join(c.tree, "d", "e"), 0o755); err != nil {
		c.t.Fatal(err)
	}
	for name, content := range files {
		WriteFile(c.t, filepath.Join(c.tree, name), content)
	}
}

func (c *cutOff) wantFiles(dir string, files map[string]string) {
	c.t.Helper()
	if !exists(filepath.Join(dir, "d", "e")) {
		c.t.Errorf("%s has lost a folder", dir)
	}
	for name, want := range files {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			c.t.Errorf("%s = %q, %v; want %q", filepath.Join(dir, name), got, err, want)
		}
	}
}

var leftover = map[string]string{"a.txt": "", "slow.txt": "sl", "mine.txt": "mine\n", ".git": "gitdir: /gone/worktrees/x\n"}

// What an interrupted add left, and git no longer knows, goes to the trash
// whole, whatever it holds.
func TestAdd_Leftover(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.leave(leftover)
	out := c.RunGitHop(t, c.main, "add", "x", "-n")
	if !strings.Contains(out, "Would move what an interrupted add left at ../x to the trash") {
		t.Errorf("dry run:\n%s", out)
	}
	c.wantFiles(c.tree, leftover)
	out = c.RunGitHopCombined(t, c.main, "add", "x")
	c.wantComplete()
	trashed, _ := filepath.Glob(filepath.Join(c.DataHome, "backups", "*", "x"))
	if len(trashed) != 1 || !strings.Contains(out, " to "+trashed[0]+"\n") {
		t.Fatalf("in the trash: %v\n%s", trashed, out)
	}
	c.wantFiles(trashed[0], leftover)
}

// Nothing is moved without a sign that an add died there, nor what a git
// still knows.
func TestAdd_LeftoverRefused(t *testing.T) {
	t.Parallel()
	const occupied = "already exists and is not an empty directory\nhint: move it away"
	refused := func(c *cutOff, want string, args ...string) {
		c.t.Helper()
		for _, args := range [][]string{append([]string{"add", "x", "-n"}, args...), append([]string{"add", "x"}, args...)} {
			if _, errOut, code := c.RunCommandWithExit(c.t, c.main, c.BinPath, args...); code != 1 || !strings.Contains(errOut, want) {
				c.t.Errorf("%v: exit %d, want %q\n%s", args, code, want, errOut)
			}
		}
		if trashed, _ := filepath.Glob(filepath.Join(c.DataHome, "backups", "*", "x")); len(trashed) > 0 {
			c.t.Errorf("in the trash: %v", trashed)
		}
	}
	t.Run("no add died there", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.fill(leftover)
		refused(c, occupied)
		refused(c, occupied) // the refused add is no sign either
		c.wantFiles(c.tree, leftover)
	})
	t.Run("one died before git made anything", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		hook := filepath.Join(c.HubPath, ".git-hop", "hooks", "pre-worktree-add")
		if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		WriteFile(t, hook, "#!/bin/sh\n. "+filepath.Join(c.RootDir, "tools", "block.sh")+"\nblock pre\n")
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		c.fill(leftover)
		c.cut(c.start("pre", c.main, "add", "x"), syscall.SIGKILL, true)
		refused(c, occupied)
		c.wantFiles(c.tree, leftover)
	})
	t.Run("removed since", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
		c.RunGitHop(t, c.main, "remove", "x", "--no-prompt")
		c.fill(leftover)
		refused(c, occupied)
		c.wantFiles(c.tree, leftover)
	})
	t.Run("pruned since", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.cut(c.start("checkout", c.main, "add", "x"), syscall.SIGKILL, true)
		if err := os.RemoveAll(c.tree); err != nil {
			t.Fatal(err)
		}
		c.RunGitHop(t, c.main, "prune")
		c.fill(leftover)
		refused(c, occupied)
		c.wantFiles(c.tree, leftover)
	})
	t.Run("a repository", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.leave(nil)
		c.RunCommand(t, c.tree, "git", "init", "-q")
		refused(c, occupied)
		c.wantFiles(c.tree, nil)
	})
	t.Run("the trash cannot take it", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.leave(leftover)
		if err := os.RemoveAll(filepath.Join(c.DataHome, "backups")); err != nil {
			t.Fatal(err)
		}
		WriteFile(t, filepath.Join(c.DataHome, "backups"), "in the way")
		_, errOut, code := c.RunCommandWithExit(t, c.main, c.BinPath, "add", "x")
		if code != 1 || !strings.Contains(errOut, "cannot move the folder an interrupted add left") || !strings.Contains(errOut, "hint: move it away, then add again") {
			t.Errorf("exit %d\n%s", code, errOut)
		}
		c.wantFiles(c.tree, leftover)
	})
	// Refused once the folder was moved, for what only the creation finds.
	t.Run("not created after all", func(t *testing.T) {
		t.Parallel()
		c := newCutOff(t)
		c.leave(leftover)
		ahead := strings.TrimSpace(c.RunCommand(t, c.main, "git", "commit-tree", "-p", "main", "-m", "ahead", "main^{tree}"))
		c.RunCommand(t, c.HubPath, "git", "branch", "-f", "x", ahead)
		refused(c, "branch 'x' already exists at", "--from", "main")
		c.wantFiles(c.tree, leftover)
		c.RunGitHop(t, c.main, "add", "x") // still known for a leftover
		c.wantComplete()
	})
}

// Killed while git's post-checkout hook runs, the checkout is complete: what
// the index lacks since was staged as deleted, and stays so.
func TestAdd_StagedDeletionStays(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.blockPostCheckout()
	c.cut(c.start("post-checkout", c.main, "add", "x"), syscall.SIGKILL, true)
	c.RunCommand(t, c.tree, "git", "rm", "-q", "z.txt")
	c.RunCommand(t, c.tree, "git", "mv", "a.txt", "b.txt")
	if out := c.RunGitHopCombined(t, c.main, "add", "x"); !strings.Contains(out, "staged as deleted, and left so: a.txt, z.txt\n") {
		t.Errorf("not named:\n%s", out)
	}
	if out := c.RunCommand(t, c.tree, "git", "status", "--porcelain"); out != "R  a.txt -> b.txt\nD  z.txt\n?? by-hook.txt\n" {
		t.Errorf("status:\n%s", out)
	}
	if c.entry() == nil {
		t.Error("not recorded")
	}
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
	c.withDocker()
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
// add finishes the worktree, keeping a .env the user has changed since.
func TestRemove_CutOffRecreatingDefault(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	c.withDocker()
	events := filepath.Join(c.RootDir, "events.jsonl")
	c.RunCommand(t, c.main, "git", "config", "--global", "hop.events.sink", "jsonl")
	c.RunCommand(t, c.main, "git", "config", "--global", "hop.events.path", events)
	c.RunGitHop(t, c.main, "add", "x")
	c.RunCommand(t, c.HubPath, "git", "worktree", "remove", "--force", c.main)
	c.editHopJSON(func(branches map[string]any) { delete(branches, "main") })

	cmd := c.start("hook", c.HubPath, "remove", "x", "--no-prompt", "--force", "--no-verify")
	if got, want := c.cut(cmd, syscall.SIGINT, true), 130; got != want {
		t.Errorf("exit status %d, want %d", got, want)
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

	env := filepath.Join(c.main, ".env")
	WriteFile(t, env, "MINE=1\n")
	c.RunGitHop(t, c.HubPath, "add", "main")
	if kept, _ := filepath.Glob(filepath.Join(c.DataHome, "backups", "*", ".env")); len(kept) != 1 {
		t.Errorf(".env in the trash: %v", kept)
	}
	if got, err := os.ReadFile(filepath.Join(c.main, "slow.txt")); err != nil || string(got) != "slow\n" {
		t.Errorf("main: slow.txt = %q, %v", got, err)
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

// Once the hub was moved, the .git file of a worktree outside it names a
// folder that is gone; the mark is found all the same.
func TestRepair_UnfinishedAfterHubMoved(t *testing.T) {
	t.Parallel()
	c := newCutOff(t)
	outside := filepath.Join(filepath.Dir(c.HubPath), "outside")
	c.RunCommand(t, c.main, "git", "config", "--global", "hop.worktreeLocation", filepath.Join(outside, "{branch}"))
	c.tree = filepath.Join(outside, "x")
	c.cut(c.start("npm", c.main, "add", "x"), syscall.SIGKILL, true)
	moved := c.HubPath + "-moved"
	if err := os.Rename(c.HubPath, moved); err != nil {
		t.Fatal(err)
	}
	c.HubPath = moved
	out := c.RunGitHopCombined(t, moved, "repair", "--force-dirty")
	if c.entry() != nil || !strings.Contains(out, "run 'git hop add x' again to finish it") {
		t.Errorf("entry = %v\n%s", c.entry(), out)
	}
}
