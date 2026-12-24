package hop

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/afero"
	"hop.top/git/internal/state"
)

// Interrupted, `git worktree add` removes its record of the worktree, then the
// folder. A process it started may still be writing there, and a second signal
// ends the removal, so some of the folder can stay, which no git knows.

// checkoutRemnant returns what is in the folder at path, files first and then
// folders, the deepest first, when it is nothing but what a checkout of branch
// wrote: its files, whole or cut off, folders, and a .git file for a worktree
// the hub no longer has. ok is false for anything else.
func (m *WorktreeManager) checkoutRemnant(hubPath, branch, path string) (all []string, ok bool) {
	links, onDisk := m.fs.(afero.LinkReader)
	if !onDisk {
		return nil, false
	}
	if info, err := lstatFile(m.fs, path); err != nil || !info.IsDir() {
		return nil, false
	}
	ref, committed := "refs/heads/"+branch, map[string]bool{}
	if out, err := m.git.RunInDir(hubPath, "git", "ls-tree", "-r", "-z", "--name-only", "--full-tree", ref); err == nil {
		for _, name := range strings.Split(out, "\x00") {
			committed[name] = true
		}
	}
	var files, folders []string
	err := afero.Walk(m.fs, path, func(file string, info os.FileInfo, err error) error {
		if err != nil || file == path {
			return err
		}
		rel, err := filepath.Rel(path, file)
		if err != nil {
			return err
		}
		switch rel = filepath.ToSlash(rel); {
		case info.IsDir():
			if info.Name() == ".git" {
				return os.ErrExist
			}
			folders = append(folders, file)
			return nil
		case rel == ".git" && m.goneWorktree(hubPath, file), committed[rel]:
			files = append(files, file)
			return nil
		}
		return os.ErrExist
	})
	if err != nil {
		return nil, false
	}
	for _, file := range files {
		rel, _ := filepath.Rel(path, file)
		if rel == ".git" {
			continue
		}
		var has string
		if info, err := lstatFile(m.fs, file); err != nil {
			return nil, false
		} else if info.Mode()&os.ModeSymlink != 0 {
			has, err = links.ReadlinkIfPossible(file)
			if err != nil {
				return nil, false
			}
		} else if data, err := afero.ReadFile(m.fs, file); err != nil {
			return nil, false
		} else {
			has = string(data)
		}
		// Both trimmed, as RunInDir trims what git says.
		wrote, err := m.git.RunInDir(hubPath, "git", "cat-file", "--filters", ref+":"+filepath.ToSlash(rel))
		if err != nil || !strings.HasPrefix(strings.TrimSpace(wrote), strings.TrimSpace(has)) {
			return nil, false
		}
	}
	slices.Reverse(folders)
	return append(files, folders...), true
}

func lstatFile(fs afero.Fs, path string) (os.FileInfo, error) {
	if l, ok := fs.(afero.Lstater); ok {
		info, _, err := l.LstatIfPossible(path)
		return info, err
	}
	return fs.Stat(path)
}

// goneWorktree reports whether the .git file names a worktree of the hub that
// its repository no longer has.
func (m *WorktreeManager) goneWorktree(hubPath, file string) bool {
	data, err := afero.ReadFile(m.fs, file)
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if err != nil || !ok || !filepath.IsAbs(dir) {
		return false
	}
	if there, err := afero.Exists(m.fs, dir); there || err != nil {
		return false
	}
	worktrees := filepath.Dir(dir)
	return state.SamePath(worktrees, filepath.Join(hubPath, "worktrees")) ||
		state.SamePath(worktrees, filepath.Join(hubPath, ".git", "worktrees"))
}

// clearCheckoutRemnant removes a checkoutRemnant at path, one file or empty
// folder at a time: what is put there meanwhile stays.
func (m *WorktreeManager) clearCheckoutRemnant(hubPath, branch, path string) error {
	all, _ := m.checkoutRemnant(hubPath, branch, path)
	for _, file := range all {
		if err := m.fs.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
