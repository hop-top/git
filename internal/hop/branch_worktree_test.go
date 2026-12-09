package hop

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/test/mocks"
)

// A hub whose default branch, next, is checked out in hops/main: the
// record and the directory carry the previous default's name.
func renamedDefaultHub(t *testing.T) (*Hub, *mocks.MockGit, string) {
	t.Helper()
	root := t.TempDir()
	hubPath := filepath.Join(root, "hub")
	hub := &Hub{Path: hubPath, Config: &config.HubConfig{
		Repo: config.RepoConfig{DefaultBranch: "next"},
		Branches: map[string]config.HubBranch{
			"main": {Path: "hops/main"},
			"feat": {Path: "hops/feat"},
		},
	}}
	g := &mocks.MockGit{WorktreeListOut: "worktree " + hubPath + "\nbare\n\n" +
		"worktree " + filepath.Join(hubPath, "hops", "main") + "\nHEAD abc\nbranch refs/heads/next\n\n" +
		"worktree " + filepath.Join(hubPath, "hops", "feat") + "\nHEAD abc\nbranch refs/heads/feat\n\n"}
	return hub, g, hubPath
}

func TestResolveBranchWorktree_ByCheckedOutBranch(t *testing.T) {
	hub, g, hubPath := renamedDefaultHub(t)

	got, ok := hub.ResolveBranchWorktree(g, "next")
	require.True(t, ok, "next is checked out at hops/main")
	assert.Equal(t, filepath.Join(hubPath, "hops", "main"), got.Path)
	assert.Equal(t, "main", got.Key, "the record is keyed by the old name")
	assert.True(t, got.CheckedOut)
}

func TestResolveBranchWorktree_FallsBackToKey(t *testing.T) {
	hub, g, hubPath := renamedDefaultHub(t)
	g.WorktreeListErr = errors.New("git failed")

	got, ok := hub.ResolveBranchWorktree(g, "feat")
	require.True(t, ok)
	assert.Equal(t, filepath.Join(hubPath, "hops", "feat"), got.Path)
	assert.Equal(t, "feat", got.Key)
	assert.False(t, got.CheckedOut)
}

// A branch no worktree has checked out is found by its key, as before.
func TestResolveBranchWorktree_KeyWithoutCheckout(t *testing.T) {
	hub, g, hubPath := renamedDefaultHub(t)

	got, ok := hub.ResolveBranchWorktree(g, "main")
	require.True(t, ok)
	assert.Equal(t, filepath.Join(hubPath, "hops", "main"), got.Path)
	assert.False(t, got.CheckedOut)
}

func TestResolveBranchWorktree_UnregisteredWorktree(t *testing.T) {
	hub, g, hubPath := renamedDefaultHub(t)
	g.WorktreeListOut += "worktree " + filepath.Join(hubPath, "hops", "plain") + "\nHEAD abc\nbranch refs/heads/plain\n\n"

	got, ok := hub.ResolveBranchWorktree(g, "plain")
	require.True(t, ok)
	assert.Equal(t, filepath.Join(hubPath, "hops", "plain"), got.Path)
	assert.Empty(t, got.Key, "hop.json has no record of it")
}

func TestResolveBranchWorktree_Unknown(t *testing.T) {
	hub, g, _ := renamedDefaultHub(t)
	_, ok := hub.ResolveBranchWorktree(g, "nope")
	assert.False(t, ok)
}
