package cmd

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/state"
)

// unreadHubs collects the hubs that leave the shared installs of a
// hopspace in doubt, and words what to do about them.
type unreadHubs struct {
	// blocked is what to do about a hub to be mended by hand.
	blocked string
	// gone are the hubs prune or doctor --fix forgets, leftovers among
	// them; commands are those that do.
	gone, leftovers, commands []string
}

// block records the first hub to be mended by hand.
func (u *unreadHubs) block(format string, args ...any) {
	if u.blocked == "" {
		u.blocked = fmt.Sprintf(format, args...)
	}
}

// addGone records a hub whose folder is gone, forgotten by command.
func (u *unreadHubs) addGone(path, command string) {
	u.gone = append(u.gone, path)
	if !slices.Contains(u.commands, command) {
		u.commands = append(u.commands, command)
	}
}

// addLeftover records a hub whose folder holds nothing of a repository:
// removed, it is a gone hub.
func (u *unreadHubs) addLeftover(path, command string) {
	u.leftovers = append(u.leftovers, path)
	u.addGone(path, command)
}

// reason says why the installs are kept and what to do, or "". A hub to
// be mended comes first: nothing else clears it.
//
// prune and doctor --fix forget every gone hub they find, a moved one or
// one on a disk not connected too, so their dry runs come first.
func (u unreadHubs) reason() string {
	if u.blocked != "" || len(u.gone) == 0 {
		return u.blocked
	}
	var b strings.Builder
	if len(u.gone) == 1 {
		fmt.Fprintf(&b, "the hub %s, which may use it, is gone.", u.gone[0])
	} else {
		fmt.Fprintf(&b, "the hubs %s, which may use it, are gone.", strings.Join(u.gone, ", "))
	}
	if len(u.leftovers) > 0 {
		fmt.Fprintf(&b, " No hop.json or repository is left in %s: move out anything needed and remove it.",
			strings.Join(u.leftovers, ", "))
	}
	b.WriteString(" If moved, move it back; if its disk is not connected, reconnect it. If deleted, run ")
	b.WriteString(strings.Join(u.commands, " --dry-run and ") + " --dry-run")
	// Plain prune and doctor see to the current hub's repository.
	if slices.ContainsFunc(u.commands, func(c string) bool { return c != pruneAll }) {
		b.WriteString(" in this hub")
	}
	fmt.Fprintf(&b, ", check that every hub listed was deleted, then run %s", strings.Join(u.commands, " and "))
	return b.String()
}

// mayHoldRepository reports whether the folder at dir has git data in it,
// at any depth: a repository, a clone or a worktree. One that cannot be
// looked into counts as having some.
func mayHoldRepository(fs afero.Fs, dir string) bool {
	root := state.ResolvePath(dir)
	found := errors.New("git data")
	err := afero.Walk(fs, root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		switch info.Name() {
		case ".git", "HEAD", "objects", "packed-refs":
			if path != root {
				return found
			}
		}
		return nil
	})
	return err != nil
}

const pruneAll = "git hop prune --all"

// pruneCommandFor is the prune that drops every one of entries when run in
// a hub of repoID. Plain prune covers that repository ID alone, and the
// hubs sharing a hopspace can have others: the same org and repo under
// another host.
func pruneCommandFor(st *state.State, repoID string, entries []hubEntry) string {
	current := st.Repositories[repoID]
	if slices.ContainsFunc(entries, func(e hubEntry) bool { return e.repo != current }) {
		return pruneAll
	}
	return "git hop prune"
}
