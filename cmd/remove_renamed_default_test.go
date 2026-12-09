package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/git"
	"hop.top/git/internal/hop"
)

// renamedDefaultHub builds a real bare hub whose default branch, next, is
// checked out in hops/main, recorded in hop.json under the key main (the
// previous default's name); a worktree for feat is what 'current' names.
func renamedDefaultHub(t *testing.T) (fs afero.Fs, hub *hop.Hub, hubPath, featPath, nextPath string) {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	gitIn(t, src, "init", "-q", "-b", "next")
	require.NoError(t, os.WriteFile(filepath.Join(src, "a"), []byte("a"), 0o644))
	gitIn(t, src, "add", "a")
	gitIn(t, src, "commit", "-q", "-m", "init")
	gitIn(t, src, "branch", "feat")

	hubPath = filepath.Join(root, "hub")
	gitIn(t, root, "clone", "-q", "--bare", src, hubPath)

	fs = afero.NewOsFs()
	var err error
	hub, err = hop.CreateHub(fs, hubPath, src, "o", "r", "next")
	require.NoError(t, err)
	nextPath = filepath.Join(hubPath, "hops", "main")
	gitIn(t, hubPath, "worktree", "add", "-q", nextPath, "next")
	require.NoError(t, hub.AddBranch("main", "main", nextPath))
	featPath = filepath.Join(hubPath, "hops", "feat")
	gitIn(t, hubPath, "worktree", "add", "-q", featPath, "feat")
	require.NoError(t, hub.AddBranch("feat", "feat", featPath))
	require.NoError(t, hop.UpdateCurrentSymlink(fs, hubPath, featPath))
	return fs, hub, hubPath, featPath, nextPath
}

// Removing the worktree 'current' names points it at the worktree the
// default branch is checked out in, not at a freshly created one, and
// warns of nothing.
func TestRemove_CurrentFollowsDefaultBranchCheckedOutUnderOtherKey(t *testing.T) {
	fs, hub, hubPath, _, nextPath := renamedDefaultHub(t)

	var err error
	_, stderr := captureStreams(t, func() {
		_, err = removeBranchWorktreeOpts(fs, git.New(), hub, hubPath, "feat", removeOptions{})
	})
	require.NoError(t, err)

	target, ok := currentLink(t, hubPath)
	require.True(t, ok, "current must exist")
	assert.Equal(t, "hops/main", target)
	assert.NotContains(t, stderr, "Failed to update current symlink")
	assert.NotContains(t, stderr, "not found in hub")
	assert.DirExists(t, nextPath)
	assert.NoDirExists(t, filepath.Join(hubPath, "hops", "next"), "no second worktree for next")
}

// The dry run says the same: it points current at the existing worktree
// and does not announce creating one.
func TestPreviewCurrentAfterRemoval_DefaultCheckedOutUnderOtherKey(t *testing.T) {
	fs, hub, hubPath, featPath, _ := renamedDefaultHub(t)

	stdout, stderr := captureStreams(t, func() {
		previewCurrentAfterRemoval(fs, git.New(), hub, hubPath, featPath)
	})
	assert.Contains(t, stdout+stderr, "Would point 'current' at 'next'")
	assert.NotContains(t, stdout+stderr, "Would create worktree")
}

// The warning, when no worktree has the default branch, names what it
// looked for.
func TestUpdateCurrentToDefault_WarningNamesWhatItLookedFor(t *testing.T) {
	fs, hub, hubPath, featPath, nextPath := renamedDefaultHub(t)
	// current is live (feat), and no worktree has next checked out.
	gitIn(t, nextPath, "checkout", "-q", "--detach")

	err := updateCurrentToDefault(fs, git.New(), hub, hubPath, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `default branch "next"`)
	assert.Contains(t, err.Error(), "git worktree list")
	assert.Contains(t, err.Error(), `record keyed "next"`)
	target, ok := currentLink(t, hubPath)
	require.True(t, ok)
	assert.Equal(t, featPath, filepath.Join(hubPath, target))
}

// The default branch's worktree cannot be removed under the name hop.json
// records it by, nor swept up by --merged.
func TestRemove_DefaultWorktreeUnderOtherKeyIsProtected(t *testing.T) {
	_, hub, hubPath, _, _ := renamedDefaultHub(t)
	g := git.New()

	assert.True(t, isDefaultWorktreeKey(g, hub, "main"))
	assert.True(t, isDefaultWorktreeKey(g, hub, "next"))
	assert.False(t, isDefaultWorktreeKey(g, hub, "feat"))

	toRemove, skipped := collectMergedCandidates(afero.NewOsFs(), g, hub, hubPath, t.TempDir(), "")
	for _, c := range append(toRemove, skipped...) {
		assert.NotEqual(t, "main", c.Branch, "the default branch's worktree is never a candidate")
	}
}
