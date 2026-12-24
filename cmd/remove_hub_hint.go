package cmd

import (
	"slices"
	"strings"

	"github.com/spf13/afero"

	"hop.top/git/internal/hop"
	"hop.top/git/internal/state"
)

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

// goneHubHint says what forgets h, a hub that keeps the hopspace for
// being gone, or "" when nothing does: prune goes by state, doctor takes
// those state has lost. usedBy and gone are the hubs that use the
// hopspace and the one removed. Only what can be run is named.
func goneHubHint(fs afero.Fs, h hopspaceHub, usedBy []string, gone removedHub) string {
	const deleted = "if that hub was deleted, "
	// A hub inside the removed one goes with it.
	stays := func(path string) bool {
		return !gone.is(path) && !isWithinPath(state.ResolvePath(path), state.ResolvePath(gone.paths[0]))
	}
	usedBy = slices.DeleteFunc(slices.Clone(usedBy), func(path string) bool { return !stays(path) })
	if len(h.recorded) == 0 {
		// doctor finds it from a hub that uses the hopspace.
		for _, path := range usedBy {
			if _, err := hop.LoadHub(fs, path); err == nil {
				return deleted + "'git hop doctor --fix' in " + path + " forgets it"
			}
		}
		return ""
	}
	// prune without --all runs in a hub of the repository.
	left := len(usedBy) > 0 || slices.ContainsFunc(h.recorded, func(e hubEntry) bool {
		return slices.ContainsFunc(e.repo.Hubs, func(o *state.HubState) bool {
			return o != nil && stays(o.Path) && hop.IsHub(fs, o.Path)
		})
	})
	if !left {
		return deleted + "'git hop prune --all' forgets it"
	}
	return deleted + "'git hop prune' (in another hub, or with --all) forgets it"
}
