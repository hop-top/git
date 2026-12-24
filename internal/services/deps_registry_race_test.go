//go:build !windows

package services_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/services"
)

func registeredKeys(t *testing.T, hopspace string) []string {
	t.Helper()
	registry, err := services.LoadRegistry(afero.NewOsFs(), hopspace)
	require.NoError(t, err)
	keys := []string{}
	for key := range registry.Entries {
		keys = append(keys, key)
	}
	return keys
}

func (f lockFixture) key(t *testing.T, wt string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(wt, "node_modules", "a"))
	require.NoError(t, err)
	rel, err := filepath.Rel(services.DepsStorePath(f.hopspace), filepath.Dir(target))
	require.NoError(t, err)
	return filepath.ToSlash(rel)
}

// Two adds at once: the first loaded the registry before the second saved
// its install, and finishes after it.
func TestRegistry_RunsFinishingTogetherKeepBothInstalls(t *testing.T) {
	f := newLockFixture(t)
	one := f.node(t, "one")
	two := f.worktree(t, "two", map[string]string{"package.json": "{}\n", "package-lock.json": `{"two":1}`})

	first := f.block(t, one)
	f.ensure(t, two)
	require.NoError(t, first.finish())

	assert.ElementsMatch(t, []string{f.key(t, one), f.key(t, two)}, registeredKeys(t, f.hopspace))
}

// env gc loads the registry, prompts, then removes: an add may register an
// install during the prompt.
func TestRegistry_GCKeepsWhatWasRegisteredDuringItsPrompt(t *testing.T) {
	f := newLockFixture(t)
	gone := f.node(t, "gone")
	f.ensure(t, gone)
	require.NoError(t, os.RemoveAll(gone))

	gc := f.manager(t, nil, nil)
	preview, _, err := gc.GarbageCollect(map[string]string{}, true)
	require.NoError(t, err)
	require.Len(t, preview, 1)

	two := f.worktree(t, "two", map[string]string{"package.json": "{}\n", "package-lock.json": `{"two":1}`})
	f.ensure(t, two)
	registry, err := services.LoadRegistry(afero.NewOsFs(), f.hopspace)
	require.NoError(t, err)
	recorded := registry.Entries[f.key(t, two)]
	require.NotEmpty(t, recorded.LockfileHash)

	gc.SetWorktreeLister(func() map[string]string { return map[string]string{"two": two} })
	removed, _, err := gc.GarbageCollect(map[string]string{}, false)
	require.NoError(t, err)

	assert.Equal(t, preview, removed)
	require.Equal(t, []string{f.key(t, two)}, registeredKeys(t, f.hopspace))
	registry, err = services.LoadRegistry(afero.NewOsFs(), f.hopspace)
	require.NoError(t, err)
	kept := registry.Entries[f.key(t, two)]
	assert.Equal(t, recorded.LockfileHash, kept.LockfileHash)
	assert.Equal(t, recorded.LockfilePath, kept.LockfilePath)
	assert.True(t, recorded.InstalledAt.Equal(kept.InstalledAt), "installedAt")
}

// midWriteFs runs read once, in the middle of a write to a file of the
// store: half of it written, the rest not yet.
type midWriteFs struct {
	afero.Fs
	read func()
}

func (m *midWriteFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := m.Fs.OpenFile(name, flag, perm)
	if err != nil || flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return file, err
	}
	return &midWriteFile{File: file, fs: m}, nil
}

type midWriteFile struct {
	afero.File
	fs *midWriteFs
}

func (f *midWriteFile) Write(p []byte) (int, error) {
	read := f.fs.read
	if read == nil {
		return f.File.Write(p)
	}
	f.fs.read = nil
	n, err := f.File.Write(p[:len(p)/2])
	if err != nil {
		return n, err
	}
	read()
	rest, err := f.File.Write(p[len(p)/2:])
	return n + rest, err
}

func TestRegistry_ReaderDuringAWriteSeesAWholeFile(t *testing.T) {
	hopspace := t.TempDir()
	first := &services.DepsRegistry{Entries: map[string]services.DepsEntry{}}
	first.AddUsage("abc123/node_modules", "one")
	require.NoError(t, first.Save(afero.NewOsFs(), hopspace))

	var read bool
	fs := &midWriteFs{Fs: afero.NewOsFs()}
	fs.read = func() {
		read = true
		assert.Contains(t, registeredKeys(t, hopspace), "abc123/node_modules")
	}
	second, err := services.LoadRegistry(fs, hopspace)
	require.NoError(t, err)
	second.AddUsage("def456/node_modules", "two")
	require.NoError(t, second.Save(fs, hopspace))

	assert.True(t, read, "the write was not observed")
}
