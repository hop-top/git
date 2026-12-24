package services

import (
	"path/filepath"
	"sort"

	"github.com/spf13/afero"
	"hop.top/git/internal/config"
	"hop.top/git/internal/state"
)

// EnvEntry is a worktree's entry in a hopspace's ports.json, and whether
// its volumes.json records volumes under the same key.
type EnvEntry struct {
	Key string
	// Branch and Worktree are the entry's, or taken from its key: a
	// branch in a hub's own hopspace, a worktree path in a shared one.
	Branch, Worktree string
	// Volumes reports whether volumes.json has an entry under Key.
	Volumes bool
}

// HubEnvEntries returns the entries of the hopspace at hopspacePath
// recorded for the hub at hubPath, by key: the ones DropHubEnvEntries
// removes. Nothing is written.
func HubEnvEntries(fs afero.Fs, hopspacePath, hubPath string) []EnvEntry {
	loader := config.NewLoader(fs)
	ports, err := loader.LoadPortsConfig(hopspacePath)
	if err != nil {
		return nil
	}
	vols, _ := loader.LoadVolumesConfig(hopspacePath)
	return envEntries(ports, vols, ofHub(hubPath))
}

// WorktreeEnvEntry returns the entry DropEnvEntry would remove for the
// worktree at worktreePath on branch, in the hub at hubPath, with the hub
// it names ("" when none) and the volume directories it records. Nothing is
// written.
func WorktreeEnvEntry(fs afero.Fs, hopspacePath, hubPath, worktreePath, branch string) (entry EnvEntry, hub string, volumes map[string]string, found bool) {
	if !hasPortsFile(fs, hopspacePath) {
		return EnvEntry{}, "", nil, false
	}
	recs, _ := LoadEnvRecords(fs, hubPath)
	self, found := recs.Self(hopspacePath, hubPath, worktreePath, branch)
	loader := config.NewLoader(fs)
	ports, err := loader.LoadPortsConfig(hopspacePath)
	if !found || err != nil {
		return EnvEntry{}, "", nil, false
	}
	vols, verr := loader.LoadVolumesConfig(hopspacePath)
	if verr != nil {
		vols = nil
	}
	entries := envEntries(ports, vols, func(key string, _ config.BranchPorts) bool { return key == self.Key })
	if len(entries) == 0 {
		return EnvEntry{}, "", nil, false
	}
	if vols != nil {
		volumes = vols.Branches[self.Key].Volumes
	}
	return entries[0], ports.Branches[self.Key].Hub, volumes, true
}

// DropHubEnvEntries removes from hopspacePath the entries recorded for
// the hub at hubPath, for a hub gone from a hopspace other hubs keep, and
// returns them. Only the records go: the volume directories they name,
// and the data in them, are left alone.
func DropHubEnvEntries(fs afero.Fs, hopspacePath, hubPath string) ([]EnvEntry, error) {
	return dropEnvEntries(fs, hopspacePath, ofHub(hubPath))
}

// DropEnvEntriesWhere is DropHubEnvEntries for the entries of recorded
// hubs that of selects, by hub and worktree as recorded.
func DropEnvEntriesWhere(fs afero.Fs, hopspacePath string, of func(hub, worktree string) bool) ([]EnvEntry, error) {
	return dropEnvEntries(fs, hopspacePath, func(key string, e config.BranchPorts) bool {
		worktree := e.Worktree
		if worktree == "" && filepath.IsAbs(key) {
			worktree = key
		}
		return e.Hub != "" && of(e.Hub, worktree)
	})
}

// ofHub selects the entries naming the hub at hubPath as theirs. An
// entry an earlier release wrote names no hub and is never selected.
func ofHub(hubPath string) func(string, config.BranchPorts) bool {
	return func(_ string, e config.BranchPorts) bool {
		return e.Hub != "" && state.SamePath(e.Hub, hubPath)
	}
}

// dropEnvEntries removes the ports.json entries drop selects, and the
// volumes.json entries under the same keys, and returns them. A file is
// written only when an entry of it goes.
func dropEnvEntries(fs afero.Fs, hopspacePath string, drop func(string, config.BranchPorts) bool) ([]EnvEntry, error) {
	if !hasPortsFile(fs, hopspacePath) {
		return nil, nil
	}
	var entries []EnvEntry
	err := WithEnvLock(fs, hopspacePath, func() error {
		var err error
		entries, err = dropEnvEntriesLocked(fs, hopspacePath, drop)
		return err
	})
	return entries, err
}

// dropEnvEntriesLocked is dropEnvEntries for a caller holding the lock
// on ports.json and volumes.json: it loads them afresh.
func dropEnvEntriesLocked(fs afero.Fs, hopspacePath string, drop func(string, config.BranchPorts) bool) ([]EnvEntry, error) {
	loader, writer := config.NewLoader(fs), config.NewWriter(fs)
	ports, err := loader.LoadPortsConfig(hopspacePath)
	if err != nil {
		return nil, nil
	}
	vols, verr := loader.LoadVolumesConfig(hopspacePath)
	if verr != nil {
		vols = nil
	}
	entries := envEntries(ports, vols, drop)
	if len(entries) == 0 {
		return nil, nil
	}
	volumes := false
	for _, e := range entries {
		delete(ports.Branches, e.Key)
		if e.Volumes {
			delete(vols.Branches, e.Key)
			volumes = true
		}
	}
	if err := writer.WritePortsConfig(hopspacePath, ports); err != nil {
		return nil, err
	}
	if volumes {
		if err := writer.WriteVolumesConfig(hopspacePath, vols); err != nil {
			// ports.json lost them already.
			for i := range entries {
				entries[i].Volumes = false
			}
			return entries, err
		}
	}
	return entries, nil
}

// hasPortsFile reports whether the hopspace at hopspacePath has a
// ports.json. A writer with nothing to change checks it before taking the
// lock, which would create the hopspace directory were it gone.
func hasPortsFile(fs afero.Fs, hopspacePath string) bool {
	ok, _ := afero.Exists(fs, filepath.Join(hopspacePath, "ports.json"))
	return ok
}

// envEntries returns the entries of ports that match selects, by key,
// noting which have volumes in vols (nil when there is none).
func envEntries(ports *config.PortsConfig, vols *config.VolumesConfig, match func(string, config.BranchPorts) bool) []EnvEntry {
	var out []EnvEntry
	for k, e := range ports.Branches {
		if !match(k, e) {
			continue
		}
		entry := EnvEntry{Key: k, Branch: e.Branch, Worktree: e.Worktree}
		if entry.Branch == "" && !filepath.IsAbs(k) {
			entry.Branch = k
		}
		if entry.Worktree == "" && filepath.IsAbs(k) {
			entry.Worktree = k
		}
		if vols != nil {
			_, entry.Volumes = vols.Branches[k]
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
