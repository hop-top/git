package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hop.top/git/internal/git"
)

// A worktree path that is a link is looked through: git removes what it
// leads to.
func TestWorktreeRemovalInside_LinkedWorktreePath(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hub := filepath.Join(root, "wt", "hub")
	require.NoError(t, os.MkdirAll(hub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(hub, "hop.json"), []byte(`{"repo":{},"branches":{}}`), 0o644))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(filepath.Join(root, "wt"), link))

	err = worktreeRemovalInside(afero.NewOsFs(), git.New(), root, link)

	assert.ErrorContains(t, err, "a hop.json that reads as a hub's: "+hub)
}
