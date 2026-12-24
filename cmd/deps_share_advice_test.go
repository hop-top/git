package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Only a folder seen to hold no git data may be advised for removal.
func TestMayHoldRepository(t *testing.T) {
	cases := map[string]struct {
		files []string
		want  bool
	}{
		"empty":              {nil, false},
		"editor leftovers":   {[]string{"notes", ".idea/workspace.xml"}, false},
		"bare repository":    {[]string{"HEAD", "objects/ab/cd"}, true},
		"objects alone":      {[]string{"objects/ab/cd"}, true},
		"packed refs alone":  {[]string{"packed-refs"}, true},
		"plain clone":        {[]string{".git/config"}, true},
		"worktree":           {[]string{"hops/feat/.git"}, true},
		"bare deeper inside": {[]string{"copy/app.git/HEAD"}, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range c.files {
				path := filepath.Join(dir, f)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o644))
			}
			assert.Equal(t, c.want, mayHoldRepository(afero.NewOsFs(), dir))
		})
	}

	t.Run("behind a symlink", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD"), nil, 0o644))
		link := filepath.Join(t.TempDir(), "hub")
		if err := os.Symlink(dir, link); err != nil {
			t.Skip("no symlinks:", err)
		}
		assert.True(t, mayHoldRepository(afero.NewOsFs(), link))
	})

	t.Run("cannot be looked into", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permissions do not stop this user")
		}
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o311))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		assert.True(t, mayHoldRepository(afero.NewOsFs(), dir))
	})
}
