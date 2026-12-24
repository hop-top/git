//go:build !windows

package services_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/services"
)

func loadRegistry(t *testing.T, hopspace string) *services.DepsRegistry {
	t.Helper()
	registry, err := services.LoadRegistry(afero.NewOsFs(), hopspace)
	require.NoError(t, err)
	return registry
}

func registryFile(hopspace string) string {
	return filepath.Join(services.DepsStorePath(hopspace), ".registry.json")
}

func TestRegistry_SavesAtOnceKeepEveryEntry(t *testing.T) {
	hopspace := t.TempDir()
	const runs = 12
	registries := make([]*services.DepsRegistry, runs)
	for i := range registries {
		registries[i] = loadRegistry(t, hopspace)
		registries[i].AddUsage(fmt.Sprintf("abc%03d/node_modules", i), "one")
		registries[i].AddUsage("def456/node_modules", fmt.Sprint(i))
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, registry := range registries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			assert.NoError(t, registry.Save(afero.NewOsFs(), hopspace))
		}()
	}
	close(start)
	wg.Wait()

	saved := loadRegistry(t, hopspace)
	assert.Len(t, saved.Entries, runs+1)
	assert.Len(t, saved.Entries["def456/node_modules"].UsedBy, runs)
}

// What a run did not change is left as another run made it.
func TestRegistry_SaveAppliesOnlyWhatChanged(t *testing.T) {
	hopspace := t.TempDir()
	fs := afero.NewOsFs()
	seed := loadRegistry(t, hopspace)
	seed.AddUsage("abc123/node_modules", "one")
	seed.AddUsage("def456/node_modules", "one")
	require.NoError(t, seed.Save(fs, hopspace))

	stale := loadRegistry(t, hopspace)

	other := loadRegistry(t, hopspace)
	other.DeleteEntry("abc123/node_modules")
	other.RemoveUsage("def456/node_modules", "one")
	other.AddUsage("def456/node_modules", "two")
	require.NoError(t, other.Save(fs, hopspace))

	require.NoError(t, stale.Save(fs, hopspace))

	saved := loadRegistry(t, hopspace)
	assert.NotContains(t, saved.Entries, "abc123/node_modules", "removed by the other run")
	assert.Equal(t, []string{"two"}, saved.Entries["def456/node_modules"].UsedBy)
	assert.Equal(t, saved.Entries, stale.Entries)
}

// The file keeps the shape and mode earlier releases wrote and read.
func TestRegistry_SaveKeepsTheFileReadable(t *testing.T) {
	hopspace := t.TempDir()
	registry := loadRegistry(t, hopspace)
	registry.UpdateEntryMetadata("abc123/node_modules", "abc123", "package-lock.json")
	require.NoError(t, registry.Save(afero.NewOsFs(), hopspace))

	info, err := os.Stat(registryFile(hopspace))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	data, err := os.ReadFile(registryFile(hopspace))
	require.NoError(t, err)
	assert.Contains(t, string(data), "{\n  \"entries\": {\n    \"abc123/node_modules\": {\n      \"lockfileHash\": \"abc123\"")
	temps, err := filepath.Glob(filepath.Join(services.DepsStorePath(hopspace), "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, temps)
}

func corrupt(t *testing.T, hopspace, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(services.DepsStorePath(hopspace), 0o755))
	require.NoError(t, os.WriteFile(registryFile(hopspace), []byte(content), 0o644))
}

func setAsides(t *testing.T, hopspace string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(registryFile(hopspace) + ".unreadable*")
	require.NoError(t, err)
	found := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		found[filepath.Ext(path)] = string(data)
	}
	return found
}

func addAndSave(t *testing.T, hopspace string) {
	t.Helper()
	registry := loadRegistry(t, hopspace)
	registry.AddUsage("def456/node_modules", "one")
	require.NoError(t, registry.Save(afero.NewOsFs(), hopspace))
}

func TestRegistry_UnreadableFileIsSetAside(t *testing.T) {
	t.Cleanup(services.SetSettleForTest(func() {}))
	hopspace := t.TempDir()
	const content = `{"entries": {"abc`
	corrupt(t, hopspace, content)

	assert.Empty(t, loadRegistry(t, hopspace).Entries)
	assert.Empty(t, setAsides(t, hopspace), "reading changes nothing")

	addAndSave(t, hopspace)
	assert.Equal(t, map[string]string{".1": content}, setAsides(t, hopspace))
	assert.Contains(t, loadRegistry(t, hopspace).Entries, "def456/node_modules")
}

// The last few are kept, and a file with nothing in it pushes none out.
func TestRegistry_SetAsideFilesAreNumbered(t *testing.T) {
	t.Cleanup(services.SetSettleForTest(func() {}))
	hopspace := t.TempDir()
	for _, content := range []string{"{1", "{2", "{3", "{4", "{5", "", " \n"} {
		corrupt(t, hopspace, content)
		addAndSave(t, hopspace)
		assert.Contains(t, loadRegistry(t, hopspace).Entries, "def456/node_modules")
	}
	assert.Equal(t, map[string]string{".3": "{3", ".4": "{4", ".5": "{5"}, setAsides(t, hopspace))
}

// A release that writes the registry in place may be half way through.
func TestRegistry_AFileBeingWrittenIsReadAgain(t *testing.T) {
	hopspace := t.TempDir()
	const whole = `{"entries": {"abc123/node_modules": {"usedBy": ["old"]}}}`
	finish := func() { corrupt(t, hopspace, whole) }
	t.Cleanup(services.SetSettleForTest(func() { finish() }))

	corrupt(t, hopspace, whole[:20])
	assert.Contains(t, loadRegistry(t, hopspace).Entries, "abc123/node_modules")

	registry := &services.DepsRegistry{Entries: map[string]services.DepsEntry{}}
	registry.AddUsage("def456/node_modules", "one")
	corrupt(t, hopspace, whole[:20])
	require.NoError(t, registry.Save(afero.NewOsFs(), hopspace))
	assert.Len(t, loadRegistry(t, hopspace).Entries, 2)
	assert.Empty(t, setAsides(t, hopspace))
}

func TestRegistry_SaveWaitsForTheLock(t *testing.T) {
	hopspace := t.TempDir()
	lock := filelock.New(filepath.Join(services.DepsStorePath(hopspace), ".locks", "registry.lock"))
	held, err := lock.TryAcquire()
	require.NoError(t, err)
	require.True(t, held)

	waiting := make(chan struct{})
	t.Cleanup(services.SetRegistryLockForTest(func(g filelock.Guard, fs afero.Fs, fn func() error) error {
		g.Timeout = time.Minute
		close(waiting)
		return g.Do(fs, fn)
	}))
	registry := loadRegistry(t, hopspace)
	registry.AddUsage("abc123/node_modules", "one")
	done := make(chan error, 1)
	go func() { done <- registry.Save(afero.NewOsFs(), hopspace) }()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatalf("saved without taking the lock: %v", err)
	}
	assert.NoFileExists(t, registryFile(hopspace))

	require.NoError(t, lock.Release())
	require.NoError(t, <-done)
	assert.FileExists(t, registryFile(hopspace))
}

func TestRegistry_SaveWithoutFileLocks(t *testing.T) {
	hopspace := t.TempDir()
	t.Cleanup(services.SetRegistryLockForTest(func(filelock.Guard, afero.Fs, func() error) error {
		return fmt.Errorf("lock: %w", errors.ErrUnsupported)
	}))
	registry := loadRegistry(t, hopspace)
	registry.AddUsage("abc123/node_modules", "one")
	require.NoError(t, registry.Save(afero.NewOsFs(), hopspace))
	assert.Contains(t, loadRegistry(t, hopspace).Entries, "abc123/node_modules")
}
