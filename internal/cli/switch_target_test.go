package cli

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/test/mocks"
)

// 'git hop next' finds the worktree next is checked out in, though
// hop.json records it under the key main (the previous default's name).
func TestResolveSwitchTarget_DefaultCheckedOutUnderOtherKey(t *testing.T) {
	hubPath := filepath.Join(t.TempDir(), "hub")
	hub := &hop.Hub{Path: hubPath, Config: &config.HubConfig{
		Repo:     config.RepoConfig{DefaultBranch: "next"},
		Branches: map[string]config.HubBranch{"main": {Path: "hops/main"}},
	}}
	g := &mocks.MockGit{WorktreeListOut: "worktree " + hubPath + "\nbare\n\n" +
		"worktree " + filepath.Join(hubPath, "hops", "main") + "\nHEAD abc\nbranch refs/heads/next\n\n"}

	got, ok := resolveSwitchTarget(g, hub, hubPath, "next")
	require.True(t, ok)
	assert.Equal(t, filepath.Join(hubPath, "hops", "main"), got)

	got, ok = resolveSwitchTarget(g, hub, hubPath, "main")
	assert.True(t, ok, "the record keyed main still answers to its key")
	assert.Equal(t, filepath.Join(hubPath, "hops", "main"), got)

	_, ok = resolveSwitchTarget(g, hub, hubPath, "ghost")
	assert.False(t, ok)
}
