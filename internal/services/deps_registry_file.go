package services

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/filelock"
	"hop.top/git/internal/output"
)

// Every git-hop run that sets up, repairs or collects dependencies changes
// deps/.registry.json, and several can at once. A run holds the registry
// it loaded for as long as its installs, prompts and worktree walks take,
// so that copy is never written back: Save reads the file again, applies
// what this run changed to it and renames a complete copy over it, all
// under <store>/.locks/registry.lock. Readers need no lock.
//
// The registry lock comes last in the lock order (see deps_lock.go): it
// may be taken while the store lock is held, and nothing is taken while it
// is held, so it cannot take part in a deadlock.

const (
	registryLockName = "registry.lock"
	// unreadableSuffix names the copy kept of a registry that could not
	// be parsed.
	unreadableSuffix = ".unreadable"
)

// registryLockTimeout bounds the wait for a lock another live process
// holds. The hold is one load-modify-save, so reaching it means that
// process is stuck.
var registryLockTimeout = 30 * time.Second

// ErrRegistryLocked is returned when the registry lock stays held past the
// timeout.
var ErrRegistryLocked = errors.New("the dependency registry is locked by another git-hop process")

// lockRegistry runs fn under g; tests replace it.
var lockRegistry = filelock.Guard.Do

const (
	// settleTries bounds the reads of a registry that does not parse: a
	// release that writes it in place may be half way through.
	settleTries = 4
	// keptUnreadable is how many unparsable registries are kept.
	keptUnreadable = 3
)

// settle waits before an unparsable registry is read again; tests replace
// it.
var settle = func() { time.Sleep(250 * time.Millisecond) }

// warnedUnreadable holds the registries already reported as unreadable.
var warnedUnreadable sync.Map

// errUnparsable marks a registry file that is there and is not a registry.
var errUnparsable = errors.New("failed to parse registry")

// readRegistry reads the registry at path, again after a moment while it
// does not parse and is still changing. content is what was read, for one
// that does not parse.
func readRegistry(fs afero.Fs, path string) (entries map[string]DepsEntry, content []byte, err error) {
	var last []byte
	for try := 1; ; try++ {
		content, err = afero.ReadFile(fs, path)
		if errors.Is(err, os.ErrNotExist) {
			return map[string]DepsEntry{}, nil, nil
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read registry: %w", err)
		}
		var registry DepsRegistry
		parseErr := json.Unmarshal(content, &registry)
		if parseErr == nil {
			if registry.Entries == nil {
				registry.Entries = map[string]DepsEntry{}
			}
			return registry.Entries, content, nil
		}
		if try == settleTries || (try > 1 && bytes.Equal(content, last)) {
			return nil, content, fmt.Errorf("%w: %w", errUnparsable, parseErr)
		}
		last = content
		settle()
	}
}

// setAside renames the unparsable registry at path to the next of its
// numbered .unreadable names and removes all but the latest few.
func setAside(fs afero.Fs, path string) (string, error) {
	prefix := filepath.Base(path) + unreadableSuffix + "."
	entries, err := afero.ReadDir(fs, filepath.Dir(path))
	if err != nil {
		return "", err
	}
	var numbers []int
	for _, e := range entries {
		if rest, ok := strings.CutPrefix(e.Name(), prefix); ok {
			if n, err := strconv.Atoi(rest); err == nil {
				numbers = append(numbers, n)
			}
		}
	}
	slices.Sort(numbers)
	next := 1
	if len(numbers) > 0 {
		next = numbers[len(numbers)-1] + 1
	}
	aside := fmt.Sprintf("%s%s.%d", path, unreadableSuffix, next)
	if err := fs.Rename(path, aside); err != nil {
		return "", err
	}
	for i := 0; i <= len(numbers)-keptUnreadable; i++ {
		old := fmt.Sprintf("%s%s.%d", path, unreadableSuffix, numbers[i])
		if err := fs.Remove(old); err != nil {
			output.Warn("could not remove %s: %v", old, err)
		}
	}
	return aside, nil
}

// LoadRegistry loads the dependency registry for a repository. A file that
// cannot be parsed (cut short by a crash, or by an earlier release that
// wrote it in place) reads as empty, with a warning: what it records is
// found again from the worktrees' links and the store.
func LoadRegistry(fs afero.Fs, repoPath string) (*DepsRegistry, error) {
	path := getRegistryPath(repoPath)
	entries, _, err := readRegistry(fs, path)
	if errors.Is(err, errUnparsable) {
		if _, warned := warnedUnreadable.LoadOrStore(path, true); !warned {
			output.Warn("%s is unreadable, going on without it (%v); installs are still found from the worktrees and the store", path, err)
		}
		entries, err = map[string]DepsEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &DepsRegistry{Entries: entries, base: cloneEntries(entries)}, nil
}

// Save applies what changed in r since it was loaded or last saved to the
// registry on disk, and leaves r holding the result.
func (r *DepsRegistry) Save(fs afero.Fs, repoPath string) error {
	return r.save(fs, repoPath, func(err error) { warnUnlocked(repoPath, err) })
}

func warnUnlocked(repoPath string, err error) {
	output.Warn("%s does not support file locks (%v): do not run git-hop commands on this repository at the same time",
		DepsStorePath(repoPath), err)
}

// warnUnsaved warns of a save that failed while another error is returned.
func warnUnsaved(err error) {
	if err != nil {
		output.Warn("failed to save registry: %v", err)
	}
}

// save is Save; unlocked is called when the filesystem has no locks, and
// the registry is then written without one.
func (r *DepsRegistry) save(fs afero.Fs, repoPath string, unlocked func(error)) error {
	ran := false
	write := func() error {
		ran = true
		return r.write(fs, repoPath)
	}
	err := lockRegistry(filelock.Guard{
		Path:    filepath.Join(DepsStorePath(repoPath), locksDir, registryLockName),
		Timeout: registryLockTimeout,
		Busy:    ErrRegistryLocked,
	}, fs, write)
	if !ran && errors.Is(err, errors.ErrUnsupported) {
		unlocked(err)
		return write()
	}
	return err
}

// write is Save's load-modify-save; the caller holds the registry lock.
func (r *DepsRegistry) write(fs afero.Fs, repoPath string) error {
	path := getRegistryPath(repoPath)
	current, content, err := readRegistry(fs, path)
	if errors.Is(err, errUnparsable) {
		// An empty one holds nothing to keep, and must not push out one
		// that does.
		if len(bytes.TrimSpace(content)) > 0 {
			aside, err := setAside(fs, path)
			if err != nil {
				return fmt.Errorf("failed to set the unreadable registry aside: %w", err)
			}
			output.Warn("set the unreadable dependency registry aside as %s; when each install was made and last used is lost", aside)
		}
		current = map[string]DepsEntry{}
	} else if err != nil {
		return err
	}

	for key := range r.deleted {
		if _, again := r.Entries[key]; !again {
			delete(current, key)
		}
	}
	for key, mine := range r.Entries {
		base, loaded := r.base[key]
		theirs, there := current[key]
		switch {
		case there:
			current[key] = mergeEntry(base, mine, theirs)
		case !loaded:
			current[key] = mine
		case mine.LastUsed.After(base.LastUsed):
			// Removed by another run since it was loaded. Recorded
			// again only if this run used it and it is still there.
			exists, err := afero.Exists(fs, getDepsPath(repoPath, key))
			if err != nil {
				return fmt.Errorf("failed to check install %s: %w", key, err)
			}
			if exists {
				current[key] = mine
			}
		}
	}

	merged := &DepsRegistry{Entries: current}
	if err := config.NewWriter(fs).WriteShared(path, merged); err != nil {
		return fmt.Errorf("failed to write registry: %w", err)
	}
	r.Entries, r.base, r.deleted = current, cloneEntries(current), nil
	return nil
}

// mergeEntry applies to theirs, the entry on disk, what changed from base,
// the entry as this run loaded it (zero if it did not), to mine.
func mergeEntry(base, mine, theirs DepsEntry) DepsEntry {
	users := []string{}
	for _, branch := range theirs.UsedBy {
		if !slices.Contains(base.UsedBy, branch) || slices.Contains(mine.UsedBy, branch) {
			users = append(users, branch)
		}
	}
	for _, branch := range mine.UsedBy {
		if !slices.Contains(base.UsedBy, branch) && !slices.Contains(users, branch) {
			users = append(users, branch)
		}
	}
	theirs.UsedBy = users
	if mine.LockfileHash != base.LockfileHash {
		theirs.LockfileHash = mine.LockfileHash
	}
	if mine.LockfilePath != base.LockfilePath {
		theirs.LockfilePath = mine.LockfilePath
	}
	if mine.LastUsed.After(theirs.LastUsed) {
		theirs.LastUsed = mine.LastUsed
	}
	if theirs.InstalledAt.IsZero() {
		theirs.InstalledAt = mine.InstalledAt
	}
	return theirs
}

func cloneEntries(entries map[string]DepsEntry) map[string]DepsEntry {
	clone := maps.Clone(entries)
	for key, entry := range clone {
		entry.UsedBy = slices.Clone(entry.UsedBy)
		clone[key] = entry
	}
	return clone
}

// saveRegistry saves the registry, warning once a run on a filesystem that
// has no locks.
func (m *DepsManager) saveRegistry() error {
	return m.Registry.save(m.fs, m.RepoPath, func(err error) {
		if !m.warnedUnlocked {
			m.warnedUnlocked = true
			warnUnlocked(m.RepoPath, err)
		}
	})
}
