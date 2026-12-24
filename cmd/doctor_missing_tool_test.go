package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/services"
)

// A missing tool on its own is a warning. A broken install that cannot be
// repaired because the tool is missing is still an error, also when another
// repair of the same branch lands: doctor's records name the branch only.
func TestFixDependencies_UnrepairableIssueStaysUnresolved(t *testing.T) {
	for name, opts := range map[string]doctorOpts{"fix": {fix: true}, "dry run": {fix: true, dryRun: true}} {
		t.Run(name, func(t *testing.T) {
			hopspace := t.TempDir()
			wt := filepath.Join(hopspace, "hops", "one")
			require.NoError(t, os.MkdirAll(filepath.Join(wt, "mdeps"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(wt, "m.lock"), []byte("m\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(wt, "n.lock"), []byte("n\n"), 0o644))
			missing := services.PackageManager{
				Name: "missing", DetectFiles: []string{"m.lock"}, LockFiles: []string{"m.lock"},
				DepsDir: "mdeps", InstallCmd: []string{"no-such-tool-for-git-hop"},
			}
			working := services.PackageManager{
				Name: "working", DetectFiles: []string{"n.lock"}, LockFiles: []string{"n.lock"},
				DepsDir: "ndeps", InstallCmd: []string{"sh", "-c", "mkdir -p ndeps/a"},
			}
			fs := afero.NewOsFs()
			registry, err := services.LoadRegistry(fs, hopspace)
			require.NoError(t, err)
			dm := services.NewDepsManagerFromParts(fs, hopspace, registry, []services.PackageManager{missing, working}, nil)
			issues, err := dm.Audit(map[string]string{"one": wt})
			require.NoError(t, err)
			require.Len(t, issues, 2)
			r := &doctorReport{}
			for _, issue := range issues {
				r.fixableIssue(doctorCheckDependencies, issue.Branch, "%s", issue.PM.DepsDir)
			}

			fixDependencies(dm, issues, 0, opts, r)

			assert.Error(t, doctorResult(*r), "an error is left unrepaired")
			kinds := map[string][]string{}
			for _, rec := range r.records {
				kinds[rec.Kind] = append(kinds[rec.Kind], rec.Message)
			}
			repaired := doctorKindFixed
			if opts.dryRun {
				repaired = doctorKindWouldFix
			}
			assert.Equal(t, []string{"repair ndeps"}, kinds[repaired])
			assert.Equal(t, []string{"repair mdeps: no-such-tool-for-git-hop not found in PATH"}, kinds[doctorKindFailed])
			assert.Equal(t, 1, r.fixed)
		})
	}
}

func TestFixDependencies_MissingToolAloneIsAWarning(t *testing.T) {
	r := &doctorReport{}
	r.record(doctorKindWarning, doctorCheckDependencies, "one", "missing mdeps: tool not found in PATH")

	fixDependencies(nil, []services.Issue{{Type: services.IssueMissingTool, Branch: "one"}}, 0, doctorOpts{fix: true}, r)

	assert.NoError(t, doctorResult(*r))
	assert.Len(t, r.records, 1)
}
