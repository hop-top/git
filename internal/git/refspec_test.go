package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writesUpstream must say what git does: a wrong yes would fail an add that
// a stale config.lock does not stop, a wrong no makes the branch under it.
func TestWritesUpstream_AsGit(t *testing.T) {
	starts := []string{
		"HEAD", "@", "main", "loc", "heads/main", "refs/heads/main", "@{u}", "main@{0}", "main...HEAD",
		"origin", "origin/main", "origin/theirs", "refs/remotes/origin/theirs", "origin/main^0",
		"tg", "other/theirs", "bare/theirs",
	}
	settings := map[string][][]string{
		"unset":                nil,
		"true":                 {{"branch.autoSetupMerge", "true"}},
		"false":                {{"branch.autoSetupMerge", "false"}},
		"always":               {{"branch.autoSetupMerge", "always"}},
		"inherit":              {{"branch.autoSetupMerge", "inherit"}},
		"simple":               {{"branch.autoSetupMerge", "simple"}},
		"negative refspec":     {{"--add", "remote.origin.fetch", "^refs/heads/theirs"}},
		"two remotes one dst":  {{"remote.fork.url", "."}, {"remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/*"}},
		"mapped into heads":    {{"--add", "remote.origin.fetch", "+refs/heads/loc:refs/heads/loc"}},
		"always, two remotes":  {{"branch.autoSetupMerge", "always"}, {"remote.fork.url", "."}, {"remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/*"}},
		"simple, mapped names": {{"branch.autoSetupMerge", "simple"}, {"remote.origin.fetch", "+refs/heads/th*:refs/remotes/other/th*"}},
	}
	for name, config := range settings {
		t.Run(name, func(t *testing.T) {
			hub := initRepoWithRemote(t)
			gitOut(t, hub, "branch", "loc", "main")
			gitOut(t, hub, "tag", "tg")
			for _, ref := range []string{"origin/theirs", "other/theirs", "bare/theirs"} {
				gitOut(t, hub, "update-ref", "refs/remotes/"+ref, "HEAD")
			}
			gitOut(t, hub, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			gitOut(t, hub, "branch", "--set-upstream-to=origin/main", "main")
			for _, kv := range config {
				gitOut(t, hub, append([]string{"config"}, kv...)...)
			}
			lock := lockConfig(t, hub)
			for _, track := range []bool{false, true} {
				for _, start := range starts {
					args := []string{"branch", "theirs", start}
					if track {
						args = []string{"branch", "--track", "theirs", start}
					}
					want := New().writesUpstream(hub, "theirs", start, track)

					cmd := exec.Command("git", args...)
					cmd.Dir = hub
					cmd.Env = append(os.Environ(), "LC_ALL=C")
					out, _ := cmd.CombinedOutput()
					wrote := strings.Contains(string(out), "could not lock config file")

					assert.Equal(t, wrote, want, "%v: %s", args, out)
					_, _ = New().Runner.RunInDir(hub, "git", "update-ref", "-d", "refs/heads/theirs")
				}
			}
			require.NoError(t, os.Remove(lock))
		})
	}
}

// The branch made for `git worktree add <path> <branch>` is the one git
// itself would have made, or none where git makes none.
func TestWorktreeAdd_GuessesAsGit(t *testing.T) {
	const all = "+refs/heads/*:refs/remotes/origin/*"
	elsewhere := "+refs/heads/*:refs/remotes/elsewhere/*"
	for name, tc := range map[string]struct {
		refs   []string
		config [][]string
	}{
		"one refspec":  {refs: []string{"origin/theirs"}},
		"no refspec":   {[]string{"origin/theirs"}, [][]string{{"--unset-all", "remote.origin.fetch"}}},
		"other branch": {[]string{"origin/theirs"}, [][]string{{"remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main"}}},
		"exact":        {[]string{"origin/theirs"}, [][]string{{"remote.origin.fetch", "+refs/heads/theirs:refs/remotes/origin/theirs"}}},
		"several": {[]string{"origin/theirs"}, [][]string{{"--unset-all", "remote.origin.fetch"},
			{"--add", "remote.origin.fetch", "+refs/pull/*:refs/remotes/origin/pr/*"},
			{"--add", "remote.origin.fetch", all}}},
		"first match wins": {[]string{"origin/theirs", "elsewhere/theirs"}, [][]string{{"remote.origin.fetch", elsewhere},
			{"--add", "remote.origin.fetch", all}}},
		"maps elsewhere":          {[]string{"elsewhere/theirs", "origin/theirs"}, [][]string{{"remote.origin.fetch", elsewhere}}},
		"maps elsewhere, not yet": {[]string{"origin/theirs"}, [][]string{{"remote.origin.fetch", elsewhere}}},
		"star inside a name":      {[]string{"x/theirs"}, [][]string{{"remote.origin.fetch", "+refs/heads/th*s:refs/remotes/x/th*s"}}},
		"negative":                {[]string{"origin/theirs"}, [][]string{{"--add", "remote.origin.fetch", "^refs/heads/theirs"}}},
		"short source":            {[]string{"origin/theirs"}, [][]string{{"remote.origin.fetch", "theirs:refs/remotes/origin/theirs"}}},
		"two remotes": {[]string{"origin/theirs", "fork/theirs"}, [][]string{{"remote.fork.url", "."},
			{"remote.fork.fetch", "+refs/heads/*:refs/remotes/fork/*"}}},
		"two remotes, default": {[]string{"origin/theirs", "fork/theirs"}, [][]string{{"remote.fork.url", "."},
			{"remote.fork.fetch", "+refs/heads/*:refs/remotes/fork/*"}, {"checkout.defaultRemote", "fork"}}},
		"two remotes, one without refspec": {[]string{"origin/theirs", "fork/theirs"}, [][]string{{"remote.fork.url", "."},
			{"checkout.defaultRemote", "fork"}}},
		"dotted remote": {[]string{"a.b/theirs"}, [][]string{{"remote.a.b.url", "."},
			{"remote.a.b.fetch", "+refs/heads/*:refs/remotes/a.b/*"}}},
	} {
		t.Run(name, func(t *testing.T) {
			state := func(add func(hub, path string) error) []string {
				hub := initRepoWithRemote(t)
				for _, ref := range tc.refs {
					// Each at a commit of its own, to tell which was taken.
					commit := gitOut(t, hub, "commit-tree", "-p", "HEAD", "-m", ref, "HEAD^{tree}")
					gitOut(t, hub, "update-ref", "refs/remotes/"+ref, commit)
				}
				for _, kv := range tc.config {
					gitOut(t, hub, append([]string{"config"}, kv...)...)
				}
				err := add(hub, filepath.Join(t.TempDir(), "wt"))
				if err != nil {
					return []string{"refused", gitOut(t, hub, "branch", "--list", "theirs")}
				}
				from := gitOut(t, hub, "log", "-1", "--format=%s", "theirs")
				return append([]string{from}, branchSettings(t, hub, "theirs")...)
			}
			plain := state(func(hub, path string) error {
				cmd := exec.Command("git", "worktree", "add", path, "theirs")
				cmd.Dir = hub
				return cmd.Run()
			})
			ours := state(func(hub, path string) error { return New().WorktreeAdd(hub, "theirs", path) })

			assert.Equal(t, plain, ours)
		})
	}
}
