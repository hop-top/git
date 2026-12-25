package hop_test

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

const insideHubJSON = `{"repo":{},"branches":{}}`

func TestInsideScan_Find(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	put := func(name, content string) {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	at := func(name string) string { return filepath.Join(root, name) }

	// The hub removed is a bare repository.
	put("hub/HEAD", "ref: refs/heads/main\n")
	put("hub/refs/.keep", "")
	put("hub/hop.json", insideHubJSON)
	put("hub/worktrees/main/gitdir", "elsewhere")
	// Its object store is not looked through, nor deeper than the entries
	// of its dependency store.
	put("hub/objects/x/hop.json", insideHubJSON)
	put("hub/deps/entry/pkg/hop.json", insideHubJSON)
	put("hub/.hop/backups/repair-1/hop.json", insideHubJSON)
	put("hub/deps/hub/hop.json", insideHubJSON)
	// A damaged hop.json may be a hub's.
	put("hub/damaged/hop.json", "{")
	put("hub/theirs/hop.json", `{"repo":"x"}`)
	put("outside/hop.json", insideHubJSON)
	require.NoError(t, os.Symlink(at("outside"), at("hub/link")))
	require.NoError(t, os.Symlink(at("outside"), at("root-link")))

	found := hop.InsideScan{
		Roots:  []string{at("hub"), at("root-link"), at("gone")},
		Self:   []string{at("hub")},
		Stores: []string{at("hub/deps")},
		Skip:   []string{at("hub/.hop/backups")},
	}.Find(afero.NewOsFs(), git.New())

	require.Len(t, found, 2, "%v", found)
	assert.Equal(t, at("hub/damaged/hop.json"), found[0].Path)
	assert.Equal(t, hop.InsideUnreadable, found[0].Kind)
	assert.Equal(t, hop.Inside{Path: at("hub/deps/hub"), Kind: hop.InsideHubConfig}, found[1])
}
