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

// --fix records no repair for what it could not repair: a warning about a
// missing tool, or a repair that turned out to need one.
func TestFixDependencies_MissingToolIsNotRecordedAsRepaired(t *testing.T) {
	hopspace := t.TempDir()
	wt := filepath.Join(hopspace, "hops", "one")
	require.NoError(t, os.MkdirAll(wt, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "m.lock"), []byte("m\n"), 0o644))
	pm := services.PackageManager{
		Name: "missing", DetectFiles: []string{"m.lock"}, LockFiles: []string{"m.lock"},
		DepsDir: "mdeps", InstallCmd: []string{"no-such-tool-for-git-hop"},
	}
	fs := afero.NewOsFs()
	registry, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	dm := services.NewDepsManagerFromParts(fs, hopspace, registry, []services.PackageManager{pm}, nil)
	issue := func(kind services.IssueType) services.Issue {
		return services.Issue{Type: kind, WorktreePath: wt, Branch: "one", PM: pm, ExpectedHash: "abc123"}
	}

	for name, kind := range map[string]services.IssueType{
		"warning":       services.IssueMissingTool,
		"failed repair": services.IssueBrokenSymlink,
	} {
		for _, opts := range []doctorOpts{{fix: true}, {fix: true, dryRun: true}} {
			if kind == services.IssueBrokenSymlink && opts.dryRun {
				continue
			}
			r := &doctorReport{}
			fixDependencies(dm, []services.Issue{issue(kind)}, 0, opts, r)
			assert.Empty(t, r.records, name)
		}
	}
}
