package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/output"
	"hop.top/git/internal/repoid"
	"hop.top/git/internal/services"
	"hop.top/git/internal/state"
)

// removeHub removes the hub at hubPath: its worktrees, the hub directory
// and its state entry, then the repository's data-home hopspace, or, when
// other hubs keep that, the hub's records in it. It returns one record per
// worktree in branch order, then the hub's, then the hopspace's when there
// is one.
//
// Volume data is kept unless deleteVolumes (--delete-volumes): the
// volume directories in the hub, and in a hopspace removed with it, are
// moved aside to the data home's orphaned-volumes directory first (or,
// when they cannot be moved, left where they are), and a hub's volumes in
// a hopspace other hubs keep stay there.
func removeHub(fs afero.Fs, hubPath string, deleteVolumes bool) []removeRecord {
	output.Info("Removing hub at %s...", hubPath)

	// Load hub to get repo info
	hub, err := hop.LoadHub(fs, hubPath)
	if err != nil {
		output.Fatal("Failed to load hub: %v", err)
	}

	repoID := repoid.For(hubPath, hub.Config.Repo)
	ref := hop.RepoRefFor(hubPath, hub.Config.Repo)

	// Which recorded paths are this hub is settled while it is there.
	before, _ := state.LoadState(fs)
	gone := removedHubAt(fs, before, hub, hubPath)

	// The volume data goes aside before anything is deleted.
	hubVols := newVolumeMove(fs, hubPath, hubPath, ref, services.HubKey(hubPath), deleteVolumes)
	hubKept, leave := hubVols.moveAside(fs, time.Now())

	// Remove all worktrees
	recs := make([]removeRecord, 0, len(hub.Config.Branches)+2)
	for branchName, branchConfig := range hub.Config.Branches {
		worktreePath := config.ResolveWorktreePath(branchConfig.Path, hubPath)
		output.Info("Removing worktree for branch %s...", branchName)

		rec := removeRecord{Kind: removeKindWorktree, Branch: branchName, Path: worktreePath, Removed: true}
		if err := removeAllExcept(fs, worktreePath, leave); err != nil {
			output.Warn("Failed to remove worktree %s: %v", branchName, err)
			rec.Removed = false
			rec.Reason = fmt.Sprintf("failed to remove worktree: %v", err)
		}
		recs = append(recs, rec)
	}
	sortRemoveRecords(recs)

	// Remove hub directory
	output.Info("Removing hub directory...")
	if err := removeAllExcept(fs, hubPath, leave); err != nil {
		hintKeptVolumes(hubKept)
		output.Fatal("Failed to remove hub directory: %v", err)
	}
	recs = append(recs, volumesRecord(removeRecord{Kind: removeKindHub, Path: hubPath, Removed: true}, hubVols, hubKept))

	// Remove from global state: this hub and its worktrees. The
	// repository's other hubs, and their worktrees, stay.
	// st is state as the removal left it, nil when it could not be
	// loaded (stErr says why).
	var st *state.State
	otherHubs := false
	stErr := state.Update(fs, func(fresh *state.State) error {
		st = fresh
		otherHubs = otherHubsInState(fresh, repoID, gone)
		return removeHubFromState(fresh, repoID, gone)
	})
	if st != nil {
		if stErr != nil {
			output.Warn("Failed to update state: %v", stErr)
		} else {
			output.Info("Removed %s", stateRemoval(repoID, hubPath, otherHubs))
		}
		stErr = nil
	}

	// A default hub's hopspace is the hub directory removed above; a
	// --global hub's is the repository's data-home hopspace, which other
	// hubs of the repository may share.
	d := dataHomeHopspaceFor(fs, st, stErr, hub, gone)
	kept := hubKept
	switch {
	case !d.exists:
	case d.remove():
		output.Info("Cleaning up hopspace data...")
		vols := newVolumeMove(fs, d.path, d.path, ref, "hopspace", deleteVolumes)
		hsKept, hsLeave := vols.moveAside(fs, time.Now())
		kept = append(kept, hsKept...)
		rec := volumesRecord(d.record(true), vols, hsKept)
		if err := removeAllExcept(fs, d.path, hsLeave); err != nil {
			output.Warn("Failed to remove hopspace data: %v", err)
			rec.Removed = false
			rec.Reason = fmt.Sprintf("failed to remove hopspace data: %v", err)
		}
		recs = append(recs, rec)
	default:
		output.Info("Keeping hopspace data at %s: %s", d.path, d.reason())
		rec := d.record(false)
		if d.ofHub {
			rec, kept = keepOrDeleteHubVolumes(fs, rec, gone.hubVolumes(fs, d.path), deleteVolumes, kept)
		}
		dropHubHopspaceRecords(fs, d, gone)
		for _, path := range gone.paths {
			if _, err := services.DropHubEnvEntries(fs, d.path, path); err != nil {
				output.Warn("Failed to update ports and volumes: %v", err)
			}
		}
		output.Hint("%s", d.hint(len(volumeDataIn(fs, d.path, d.path)) > 0))
		recs = append(recs, rec)
	}
	hintKeptVolumes(kept)

	output.Success("Successfully removed hub: %s", hubPath)
	return recs
}

// volumesRecord adds to rec what the removal did with the volume data v
// found: kept at kept, or deleted.
func volumesRecord(rec removeRecord, v volumeMove, kept []string) removeRecord {
	rec.Volumes = v.state()
	switch rec.Volumes {
	case volumesKept:
		rec.VolumePaths = kept
	case volumesDeleted:
		rec.VolumePaths = v.paths
	}
	return rec
}

// keepOrDeleteHubVolumes deals with dir, the removed hub's volumes in a
// hopspace other hubs keep ("" when it has none): they stay, unless
// deleteVolumes. It returns rec with what was done, and kept with the
// directory added when it stays.
func keepOrDeleteHubVolumes(fs afero.Fs, rec removeRecord, dir string, deleteVolumes bool, kept []string) (removeRecord, []string) {
	if dir == "" {
		return rec, kept
	}
	rec.VolumePaths = []string{dir}
	if !deleteVolumes {
		rec.Volumes = volumesKept
		return rec, append(kept, dir)
	}
	if err := fs.RemoveAll(dir); err != nil {
		output.Warn("Failed to delete volume data %s: %v", dir, err)
		rec.Volumes = volumesKept
		return rec, append(kept, dir)
	}
	output.Info("Deleted volume data %s", dir)
	rec.Volumes = volumesDeleted
	return rec, kept
}

// dropHubHopspaceRecords removes the worktree records of the removed hub
// from the data-home hopspace d, kept for the other hubs that share it. A
// failure is a warning: the hub is gone either way, and doctor reports
// records whose hub no longer exists.
func dropHubHopspaceRecords(fs afero.Fs, d dataHomeHopspace, gone removedHub) {
	if !d.ofHub || d.recordsUnread {
		return
	}
	hs, err := hop.LoadHopspace(fs, d.path)
	var keys []string
	for _, path := range gone.paths {
		if err != nil {
			break
		}
		var dropped []string
		dropped, err = hs.DropHubRecords(path)
		keys = append(keys, dropped...)
	}
	if len(keys) > 0 {
		output.Info("Dropped %d record(s) of hub %s from %s", len(keys), gone.paths[0], filepath.Join(d.path, "hop.json"))
	}
	if err != nil {
		output.Warn("Failed to drop the hub's records from %s: %v", filepath.Join(d.path, "hop.json"), err)
	}
}

// previewHubHopspaceRecords says which records dropHubHopspaceRecords
// would remove.
func previewHubHopspaceRecords(fs afero.Fs, d dataHomeHopspace, gone removedHub) {
	if !d.ofHub {
		return
	}
	hs, err := hop.LoadHopspace(fs, d.path)
	if err != nil {
		return
	}
	keys := map[string]bool{}
	for _, path := range gone.paths {
		for _, k := range hs.HubRecords(path) {
			// Through a symlink that goes alone, the records of the
			// directory it leads to stay.
			if e, ok := hs.Config.Branches[k]; !ok || e.Hub == "" || gone.is(e.Hub) {
				keys[k] = true
			}
		}
	}
	if len(keys) > 0 {
		output.Info("[dry-run] Would drop %d record(s) of hub %s from %s", len(keys), gone.paths[0], filepath.Join(d.path, "hop.json"))
	}
}

// otherHubsInState reports whether state records a hub of repoID other
// than the removed one, i.e. whether the repository stays in state once
// that hub is removed.
func otherHubsInState(st *state.State, repoID string, gone removedHub) bool {
	repo, ok := st.Repositories[repoID]
	if !ok {
		return false
	}
	for _, h := range repo.Hubs {
		if h != nil && !gone.is(h.Path) {
			return true
		}
	}
	return false
}

// removeHubFromState takes the removed hub, under each of its paths, and
// its worktrees out of repoID.
func removeHubFromState(st *state.State, repoID string, gone removedHub) error {
	err := st.RemoveHub(repoID, gone.paths[0])
	for _, path := range gone.paths[1:] {
		// The repository goes with its last hub.
		if err == nil && st.Repositories[repoID] != nil {
			err = st.RemoveHub(repoID, path)
		}
	}
	return err
}

// stateRemoval says what removing the hub at hubPath takes out of state:
// the whole repository, or only this hub when others stay.
func stateRemoval(repoID, hubPath string, otherHubs bool) string {
	if otherHubs {
		return fmt.Sprintf("hub %s from state ('%s' keeps its other hubs)", hubPath, repoID)
	}
	return fmt.Sprintf("'%s' from state", repoID)
}

// dataHomeHopspace is what removing a hub does to its repository's
// data-home hopspace ($GIT_HOP_DATA_HOME/<org>/<repo>, where clone
// --global keeps it).
type dataHomeHopspace struct {
	path   string
	exists bool
	// usedBy lists the other hubs known to use it.
	usedBy []string
	// doubt says why another hub may use it, when none is known to: it
	// is kept then too.
	doubt string
	// recordsUnread is set when its hop.json could not be read, so there
	// are no records to drop.
	recordsUnread bool
	// stateErr is set when state could not be read: which hubs use the
	// hopspace is then unknown, and it is kept.
	stateErr error
	// goneHint is what forgets a hub that keeps it for being gone.
	goneHint string
	// ofHub reports whether the hub removed uses it (is marked global),
	// i.e. whether it records that hub's worktrees.
	ofHub bool
}

// remove reports whether the hopspace goes with the hub: it is there and
// no other hub uses it or may.
func (d dataHomeHopspace) remove() bool {
	return d.exists && d.stateErr == nil && len(d.usedBy) == 0 && d.doubt == ""
}

// reason says why the hopspace is kept, or why it goes.
func (d dataHomeHopspace) reason() string {
	switch {
	case d.stateErr != nil:
		return fmt.Sprintf("cannot tell whether another hub uses it (%v)", d.stateErr)
	case len(d.usedBy) > 0:
		return "still used by " + strings.Join(d.usedBy, ", ")
	case d.doubt != "":
		return d.doubt
	default:
		return "no other hub uses it"
	}
}

// hint says what becomes of a kept hopspace. volumes is whether it holds
// volume data, to be looked at before deleting it by hand.
func (d dataHomeHopspace) hint(volumes bool) string {
	switch {
	case d.stateErr != nil:
		return "repair state.json; it is removed along with the last hub that uses it"
	case len(d.usedBy) == 0:
		hint := "delete it by hand once no worktree links into it"
		if volumes {
			hint += " and its volume data is not needed"
		}
		return joinHint(d.goneHint, hint)
	case d.doubt != "":
		return joinHint(d.doubt+": while that holds, removing the last hub that uses it keeps it too", d.goneHint)
	}
	return "it is removed along with the last hub that uses it"
}

// joinHint joins the parts of a hint that are not empty.
func joinHint(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(p string) bool { return p == "" }), "; ")
}

// record is the hopspace's remove record: removed, or kept and why.
func (d dataHomeHopspace) record(removed bool) removeRecord {
	rec := removeRecord{Kind: removeKindHopspace, Path: d.path, Removed: removed}
	if !removed {
		rec.Reason = d.reason()
	}
	return rec
}

// dataHomeHopspaceFor decides the fate of the data-home hopspace of
// hub's repository when the hub gone is removed. st is the state (stErr
// the error reading it); the removed hub's own entries are ignored.
func dataHomeHopspaceFor(fs afero.Fs, st *state.State, stErr error, hub *hop.Hub, gone removedHub) dataHomeHopspace {
	hubPath := gone.paths[0]
	path := hop.GetHopspacePath(hop.GetGitHopDataHome(), hop.RepoRefFor(hubPath, hub.Config.Repo))
	d := dataHomeHopspace{path: path, stateErr: stErr}
	d.ofHub = state.SamePath(hop.ResolveHopspacePath(hubPath, hub.Config.Repo), path)
	d.exists, _ = afero.DirExists(fs, path)
	if !d.exists || stErr != nil {
		return d
	}
	everyHub := func(*state.RepositoryState, *state.HubState) bool { return true }
	hubs, records, err := hopspaceHubs(fs, st, path, hubPath, everyHub)
	switch {
	case err == nil:
	case !errors.Is(err, os.ErrNotExist):
		d.recordsUnread = true
		d.mayBeUsed("cannot tell whether another hub uses it (cannot read %s: %v)", hopspaceRecordsPath(path), err)
	case d.ofHub:
		// The hub removed uses it, so it had records: they are lost.
		d.recordsUnread = true
		d.mayBeUsed("cannot tell whether another hub uses it (%s is missing)", hopspaceRecordsPath(path))
	}
	hubs = slices.DeleteFunc(hubs, func(h hopspaceHub) bool { return gone.is(h.path) })
	// hopspaceHubs leaves out what resolves to hubPath, which for a
	// symlink still there includes the directory it leads to.
	for _, p := range gone.stays {
		if !slices.ContainsFunc(hubs, func(h hopspaceHub) bool { return state.SamePath(h.path, p) }) {
			hubs = append(hubs, hopspaceHub{path: p, recorded: hubEntriesAt(st, p)})
		}
	}
	// The first hub found gone, when that is why the hopspace is in doubt.
	var missing *hopspaceHub
	for _, h := range hubs {
		// Gone, but with records here: it may have been moved rather
		// than deleted, its worktrees still linking into the store.
		if _, err := fs.Stat(h.path); h.named && errors.Is(err, os.ErrNotExist) {
			if d.doubt == "" {
				missing = &h
			}
			d.mayBeUsed("the hub %s, which may use it, is gone", h.path)
			continue
		}
		if len(h.recorded) > 0 {
			// Any entry of it that says so: another can be stale.
			if slices.ContainsFunc(h.recorded, func(e hubEntry) bool {
				return hubUsesHopspace(fs, e.repo, e.hub, path)
			}) {
				d.usedBy = append(d.usedBy, h.path)
			}
			continue
		}
		other, err := hop.LoadHub(fs, h.path)
		if err != nil {
			d.mayBeUsed("the hub %s, which may use it, cannot be read (%v)", h.path, err)
			continue
		}
		if state.SamePath(hop.ResolveHopspacePath(h.path, other.Config.Repo), path) {
			d.usedBy = append(d.usedBy, h.path)
		}
	}
	if wt := unownedWorktree(fs, records, hub, hubPath, hubs); wt != "" {
		d.mayBeUsed("the worktree %s, recorded in it without its hub, may use it", wt)
	}
	sort.Strings(d.usedBy)
	if missing != nil {
		d.goneHint = goneHubHint(fs, *missing, d.usedBy, gone)
	}
	return d
}

// goneHubHint says what forgets h, a hub that keeps the hopspace for
// being gone, or "" when nothing does: prune goes by state, doctor takes
// those state has lost. usedBy and gone are the hubs that use the
// hopspace and the one removed. Only what can be run is named.
func goneHubHint(fs afero.Fs, h hopspaceHub, usedBy []string, gone removedHub) string {
	const deleted = "if that hub was deleted, "
	if len(h.recorded) == 0 {
		// doctor finds it from a hub that uses the hopspace.
		if len(usedBy) == 0 {
			return ""
		}
		return deleted + "'git hop doctor --fix' in another hub forgets it"
	}
	// prune without --all runs in a hub of the repository.
	left := len(usedBy) > 0 || slices.ContainsFunc(h.recorded, func(e hubEntry) bool {
		return slices.ContainsFunc(e.repo.Hubs, func(o *state.HubState) bool {
			return o != nil && !gone.is(o.Path) && hop.IsHub(fs, o.Path)
		})
	})
	if !left {
		return deleted + "'git hop prune --all' forgets it"
	}
	return deleted + "'git hop prune' (in another hub, or with --all) forgets it"
}

// mayBeUsed keeps the first reason found to doubt that no hub uses d.
func (d *dataHomeHopspace) mayBeUsed(format string, args ...any) {
	if d.doubt == "" {
		d.doubt = fmt.Sprintf(format, args...)
	}
}

// unownedWorktree returns the first worktree on disk that records name
// without a hub, as earlier releases wrote them, and that is neither one
// of the hub removed (at hubPath) or of hubs, as their hop.json lists
// them, nor inside one of those hubs, or "".
func unownedWorktree(fs afero.Fs, records []config.HopspaceBranch, hub *hop.Hub, hubPath string, hubs []hopspaceHub) string {
	own := make([]string, 0, len(hub.Config.Branches))
	for _, b := range hub.Config.Branches {
		own = append(own, config.ResolveWorktreePath(b.Path, hubPath))
	}
	dirs := []string{hubPath}
	for _, h := range hubs {
		dirs = append(dirs, h.path)
		if other, err := hop.LoadHub(fs, h.path); err == nil {
			for _, b := range other.Config.Branches {
				own = append(own, config.ResolveWorktreePath(b.Path, h.path))
			}
		}
	}
	for _, rec := range records {
		if rec.Hub != "" || !filepath.IsAbs(rec.Path) || containsPath(own, rec.Path) {
			continue
		}
		at := state.ResolvePath(rec.Path)
		if slices.ContainsFunc(dirs, func(dir string) bool { return isWithinPath(at, state.ResolvePath(dir)) }) {
			continue
		}
		if _, err := fs.Stat(rec.Path); !errors.Is(err, os.ErrNotExist) {
			return rec.Path
		}
	}
	return ""
}

// hubUsesHopspace reports whether the recorded hub h uses the hopspace
// at path. Its own marker decides, as hop.ResolveHopspacePath does. A
// hub whose directory is gone uses nothing. One whose hop.json cannot be
// read falls back on the mode state recorded for it, so a hub that may
// still be repaired keeps its hopspace.
func hubUsesHopspace(fs afero.Fs, repo *state.RepositoryState, h *state.HubState, path string) bool {
	if _, err := fs.Stat(h.Path); errors.Is(err, os.ErrNotExist) {
		return false
	}
	if other, err := hop.LoadHub(fs, h.Path); err == nil {
		return state.SamePath(hop.ResolveHopspacePath(h.Path, other.Config.Repo), path)
	}
	return h.Mode == state.HubModeGlobal &&
		state.SamePath(hop.GetHopspacePath(hop.GetGitHopDataHome(), hop.NewRepoRef(repo.URI, repo.Org, repo.Repo).In(h.Path)), path)
}
