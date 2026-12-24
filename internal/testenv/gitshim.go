package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// GitShim stands a script in front of git on PATH, for tests of a config
// git cannot write.
type GitShim struct {
	// ReleaseLock is a config.lock removed once git has refused a write on
	// it, so that the next try succeeds: released on what happened, not
	// after a time a slow machine may spend before the first try.
	ReleaseLock string
	// Translate says it in another language, as a translated git does,
	// unless LC_ALL=C.
	Translate bool
	// FailBranch makes `git branch` create the branch and then fail, as
	// one that cannot write the config for a full disk does.
	FailBranch bool
}

// Install puts the shim on PATH for the test and returns how many writes
// git has refused.
func (s GitShim) Install(t *testing.T) (refused func() int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the git shim is a shell script")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "refused")
	script := fmt.Sprintf("#!/bin/sh\nerr=$(mktemp)\n'%s' \"$@\" 2>\"$err\"\nrc=$?\n", real)
	script += fmt.Sprintf("if grep -q 'could not lock config file' \"$err\"; then\n  echo x >>'%s'\n", log)
	if s.ReleaseLock != "" {
		script += fmt.Sprintf("  rm -f '%s'\n", s.ReleaseLock)
	}
	script += "fi\n"
	if s.FailBranch {
		// Creating only: the other forms of git branch start with an option.
		script += "if [ \"$1\" = branch ] && { [ \"${2#-}\" = \"$2\" ] || [ \"$2\" = --track ]; } && [ $rc = 0 ]; then\n" +
			"  echo 'error: could not write config file config: No space left on device' >>\"$err\"\n  rc=128\nfi\n"
	}
	if s.Translate {
		script += "if [ \"$LC_ALL\" != C ]; then\n" +
			"  sed -e 's/could not lock config file/impossible de verrouiller le fichier de configuration/' " +
			"-e 's/File exists/Le fichier existe/' \"$err\" >&2\nelse\n  cat \"$err\" >&2\nfi\n"
	} else {
		script += "cat \"$err\" >&2\n"
	}
	script += "rm -f \"$err\"\nexit $rc\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() int {
		data, _ := os.ReadFile(log)
		return strings.Count(string(data), "x")
	}
}
