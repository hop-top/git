package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
)

// markNotExisting leaves the hub's record of path marked exists=false, as
// the stale record of the renamed default branch's worktree was.
func markNotExisting(t *testing.T, hubPath, key, path string) {
	t.Helper()
	hs, err := hop.LoadHopspace(afero.NewOsFs(), hubPath)
	require.NoError(t, err)
	require.NoError(t, hs.Update(hubPath, func(cfg *config.HopspaceConfig) error {
		e := cfg.Branches[key]
		e.Exists = false
		e.Path = path
		cfg.Branches[key] = e
		return nil
	}))
}

func hopJSONBranches(t *testing.T, hubPath string) map[string]map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(hubPath, "hop.json"))
	require.NoError(t, err)
	var doc struct {
		Branches map[string]map[string]any `json:"branches"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	return doc.Branches
}

func doctorRecordsOf(r doctorReport, kind string) []string {
	var subjects []string
	for _, rec := range r.records {
		// Records of a branch, not of the fixture's other findings
		// (its hub path, say).
		if rec.Kind == kind && !filepath.IsAbs(rec.Subject) {
			subjects = append(subjects, rec.Subject)
		}
	}
	return subjects
}

// A record keyed main, with next checked out at its path, is reported;
// --dry-run changes nothing; --fix rekeys it, and the stale exists=false
// goes with it.
func TestDoctor_RecordNamedAfterAnotherBranch(t *testing.T) {
	fs, hub, hubPath, _, nextPath := renamedDefaultHub(t)
	markNotExisting(t, hubPath, "main", nextPath)
	g := git.New()

	// Report only.
	var r doctorReport
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{}, &r) })
	assert.Contains(t, doctorRecordsOf(r, doctorKindIssue), "main")
	assert.Contains(t, hopJSONBranches(t, hubPath), "main")

	// Dry run.
	r = doctorReport{}
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{fix: true, dryRun: true}, &r) })
	assert.Contains(t, doctorRecordsOf(r, doctorKindWouldFix), "main")
	assert.Contains(t, hopJSONBranches(t, hubPath), "main", "dry-run leaves hop.json alone")
	assert.NotContains(t, hopJSONBranches(t, hubPath), "next")

	// Fix.
	r = doctorReport{}
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{fix: true}, &r) })
	assert.Empty(t, doctorRecordsOf(r, doctorKindFailed))
	branches := hopJSONBranches(t, hubPath)
	assert.NotContains(t, branches, "main")
	require.Contains(t, branches, "next")
	assert.Equal(t, true, branches["next"]["exists"], "stale exists=false is cleared")
	assert.Equal(t, "main", filepath.Base(branches["next"]["path"].(string)), "the directory is not renamed")

	reloaded, err := hop.LoadHub(fs, hubPath)
	require.NoError(t, err)
	wt, ok := reloaded.ResolveBranchWorktree(g, "next")
	require.True(t, ok)
	assert.Equal(t, "next", wt.Key)
	_ = hub

	// Healthy now.
	r = doctorReport{}
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{}, &r) })
	assert.Empty(t, doctorRecordsOf(r, doctorKindIssue))
}

// exists=false on a path that exists is reported and repaired on its own,
// with no key mismatch.
func TestDoctor_StaleExistsFalse(t *testing.T) {
	fs, _, hubPath, featPath, _ := renamedDefaultHub(t)
	markNotExisting(t, hubPath, "feat", featPath)
	g := git.New()

	var r doctorReport
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{}, &r) })
	assert.Contains(t, doctorRecordsOf(r, doctorKindIssue), "feat")

	r = doctorReport{}
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{fix: true}, &r) })
	assert.Equal(t, true, hopJSONBranches(t, hubPath)["feat"]["exists"])
}

// A checked-out branch with a record of its own is not rekeyed over.
func TestDoctor_RecordNamedAfterAnotherBranch_TargetTaken(t *testing.T) {
	fs, hub, hubPath, _, nextPath := renamedDefaultHub(t)
	require.NoError(t, hub.AddBranch("next", "next", filepath.Join(hubPath, "hops", "elsewhere")))
	g := git.New()

	var r doctorReport
	captureStreams(t, func() { checkHub(fs, g, hubPath, doctorOpts{fix: true}, &r) })
	assert.Contains(t, hopJSONBranches(t, hubPath), "main", "nothing overwritten")
	assert.Equal(t, nextPath, config.ResolveWorktreePath(hub.Config.Branches["main"].Path, hubPath))
	assert.Contains(t, doctorRecordsOf(r, doctorKindIssue), "main")
}
