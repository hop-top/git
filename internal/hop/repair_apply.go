package hop

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/afero"

	"hop.top/git/internal/config"
	"hop.top/git/internal/git"
)

// Applier executes Plan actions against a hub. Each apply method returns
// (changed, err): changed=true when the action actually mutated state,
// false when it was a NoOp; err propagates the first failure.
//
// Applier stops at the first failure; callers do not invoke subsequent
// actions when err != nil.
type Applier struct {
	fs  afero.Fs
	git git.GitInterface
	// onAction, when set, is called after each action applies cleanly.
	onAction func()
}

// NewApplier constructs an Applier.
func NewApplier(fs afero.Fs, g git.GitInterface) *Applier {
	return &Applier{fs: fs, git: g}
}

// OnAction registers fn to be called after each action applies cleanly,
// NoOps included, so a caller can report progress over plan.Actions.
func (a *Applier) OnAction(fn func()) *Applier {
	a.onAction = fn
	return a
}

// Apply runs every Action in plan in order. It returns the count of
// actions that mutated state and the first error encountered (or nil).
//
// hubPath is needed because some applier paths invoke git inside the hub.
func (a *Applier) Apply(plan *Plan) (int, error) {
	mutations := 0
	for i := range plan.Actions {
		changed, err := a.applyOne(plan.HubPath, &plan.Actions[i])
		if err != nil {
			return mutations, fmt.Errorf("action %d (%s on %s): %w",
				i, plan.Actions[i].Kind, plan.Actions[i].WorktreePath, err)
		}
		if changed {
			mutations++
		}
		if a.onAction != nil {
			a.onAction()
		}
	}
	return mutations, nil
}

func (a *Applier) applyOne(hubPath string, action *Action) (bool, error) {
	switch action.Kind {
	case ActionNoOp:
		return false, nil
	case ActionRewriteGitdir:
		return a.rewriteGitdir(hubPath, action)
	case ActionRegisterWithGit:
		return a.registerWithGit(hubPath, action)
	case ActionUnregisterFromGit:
		return a.unregisterFromGit(hubPath, action)
	case ActionUpdateHopJSON:
		return a.updateHopJSON(hubPath, action)
	case ActionRecordBase:
		return a.recordBase(hubPath, action)
	case ActionRestoreFetchRefspec:
		return a.restoreFetchRefspec(action)
	default:
		return false, fmt.Errorf("unknown action kind %d", action.Kind)
	}
}

// restoreFetchRefspec writes the standard +refs/heads/*:refs/remotes/origin/*
// refspec into the hub's [remote "origin"] config and re-fetches origin
// so refs/remotes/origin/* gets populated. Idempotent: --replace-all
// overwrites any prior value (avoiding duplicate entries on re-apply).
// Post-action verify reads the config back and confirms the value.
//
// The fetch is best-effort — a network failure leaves the config fixed
// (which is what permanently breaks fetches for future runs); the caller
// gets a non-fatal error so they know the immediate refresh didn't land.
func (a *Applier) restoreFetchRefspec(action *Action) (bool, error) {
	hubPath := action.WorktreePath
	refspec := action.NewValue
	if refspec == "" {
		return false, fmt.Errorf("restore-fetch-refspec action has empty NewValue")
	}
	err := git.WriteConfig(a.git, hubPath, func() error {
		_, err := a.git.RunInDir(hubPath, "git", "config", "--replace-all", "remote.origin.fetch", refspec)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("git config: %w", err)
	}
	if _, err := a.git.RunInDir(hubPath, "git", git.FetchArgs("origin")...); err != nil {
		return true, fmt.Errorf("post-action fetch: %w", err)
	}
	got, err := a.git.GetConfig(hubPath, "remote.origin.fetch")
	if err != nil {
		return true, fmt.Errorf("post-action verify (read): %w", err)
	}
	if strings.TrimSpace(got) != refspec {
		return true, fmt.Errorf("post-action verify: refspec mismatch (got %q, want %q)",
			strings.TrimSpace(got), refspec)
	}
	return true, nil
}

// recordBase writes HubBranch.Base for a single hub entry. The branch
// is located by reverse-lookup from the worktree path; the new base is
// taken from action.NewValue. Skipped when Base is already set
// (idempotent: a second run is a no-op).
func (a *Applier) recordBase(hubPath string, action *Action) (bool, error) {
	hub, err := LoadHub(a.fs, hubPath)
	if err != nil {
		return false, fmt.Errorf("load hub: %w", err)
	}
	var branchName, newBase string
	err = hub.Update(func(cfg *config.HubConfig) error {
		branchName = branchKeyForPath(cfg.Branches, hubPath, action.WorktreePath)
		if branchName == "" {
			return fmt.Errorf("cannot determine branch for %s from hop.json", action.WorktreePath)
		}
		b := cfg.Branches[branchName]
		if b.Base != nil {
			// Already set — either the planner raced with another run or
			// this is a re-apply. Either way, nothing to do.
			return errUnchanged
		}
		if action.NewValue == "" {
			return fmt.Errorf("record-base action has empty NewValue for %s", branchName)
		}
		newBase = action.NewValue
		b.Base = &newBase
		cfg.Branches[branchName] = b
		return nil
	})
	if err != nil {
		if newBase != "" {
			return true, fmt.Errorf("save hub: %w", err)
		}
		return false, err
	}
	if newBase == "" {
		return false, nil
	}

	reloaded, err := LoadHub(a.fs, hubPath)
	if err != nil {
		return true, fmt.Errorf("post-action verify (reload): %w", err)
	}
	got := reloaded.Config.Branches[branchName].Base
	if got == nil || *got != newBase {
		return true, fmt.Errorf("post-action verify: base not persisted for %s", branchName)
	}
	return true, nil
}

// rewriteGitdir delegates to `git worktree repair` from the hub. Git's
// repair walks every worktree's .git pointer and rewrites stale ones —
// idempotent and safe to run when only one is broken.
//
// Post-condition: the .git pointer's gitdir target now exists on disk.
func (a *Applier) rewriteGitdir(hubPath string, action *Action) (bool, error) {
	if err := a.git.WorktreeRepair(hubPath); err != nil {
		return false, fmt.Errorf("git worktree repair: %w", err)
	}
	if err := verifyGitdirHealthy(a.fs, action.WorktreePath); err != nil {
		return true, fmt.Errorf("post-action verify: %w", err)
	}
	return true, nil
}

// registerWithGit adds an existing on-disk worktree to git's registry.
// We use `git worktree add <path> <branch>` (linking mode), assuming the
// branch already exists since the directory was created by an earlier
// `git hop add`.
func (a *Applier) registerWithGit(hubPath string, action *Action) (bool, error) {
	branch := branchFromHubByPath(a.fs, hubPath, action.WorktreePath)
	if branch == "" {
		return false, fmt.Errorf("cannot determine branch for %s from hop.json", action.WorktreePath)
	}
	if err := a.git.WorktreeAdd(hubPath, branch, action.WorktreePath); err != nil {
		return false, fmt.Errorf("git worktree add: %w", err)
	}
	out, err := a.git.WorktreeListPorcelain(hubPath)
	if err != nil {
		return true, fmt.Errorf("post-action verify (list): %w", err)
	}
	if !pathInRegistered(action.WorktreePath, parsePorcelainWorktrees(out)) {
		return true, fmt.Errorf("post-action verify: %s not in registry after add", action.WorktreePath)
	}
	return true, nil
}

// unregisterFromGit prunes git's registry of stale entries. `git worktree
// prune` removes administrative files for worktrees whose directories
// have been deleted — exactly the action we want here.
func (a *Applier) unregisterFromGit(hubPath string, action *Action) (bool, error) {
	if err := a.git.WorktreePrune(hubPath); err != nil {
		return false, fmt.Errorf("git worktree prune: %w", err)
	}
	out, err := a.git.WorktreeListPorcelain(hubPath)
	if err != nil {
		return true, fmt.Errorf("post-action verify (list): %w", err)
	}
	if pathInRegistered(action.WorktreePath, parsePorcelainWorktrees(out)) {
		return true, fmt.Errorf("post-action verify: %s still registered after prune", action.WorktreePath)
	}
	return true, nil
}

// updateHopJSON realigns hop.json with reality. Two sub-cases:
//
//   - hop.json references a path that does not exist on disk: drop the entry.
//   - git registry has a worktree hop.json doesn't know about: add the entry,
//     under the branch git has checked out there (action.NewValue, which
//     the planner reads from `git worktree list --porcelain`), with the
//     absolute path add and clone record. The directory name is never a
//     stand-in for the branch: the two differ for any worktree added by
//     hand with a directory of its own.
func (a *Applier) updateHopJSON(hubPath string, action *Action) (bool, error) {
	hub, err := LoadHub(a.fs, hubPath)
	if err != nil {
		return false, fmt.Errorf("load hub: %w", err)
	}
	exists, _ := afero.DirExists(a.fs, action.WorktreePath)

	changed := false
	err = hub.Update(func(cfg *config.HubConfig) error {
		branchInHub := branchKeyForPath(cfg.Branches, hubPath, action.WorktreePath)
		switch {
		case branchInHub != "" && !exists:
			delete(cfg.Branches, branchInHub)
		case branchInHub == "" && exists:
			branch := action.NewValue
			if branch == "" {
				return fmt.Errorf("no branch checked out at %s to record it under", action.WorktreePath)
			}
			if other, ok := cfg.Branches[branch]; ok {
				return fmt.Errorf("hop.json already lists branch %q at %s", branch, other.Path)
			}
			cfg.Branches[branch] = config.HubBranch{Path: action.WorktreePath, HopspaceBranch: branch}
		default:
			return errUnchanged
		}
		changed = true
		return nil
	})
	if err != nil {
		if changed {
			return true, fmt.Errorf("save hub: %w", err)
		}
		return false, err
	}
	if !changed {
		return false, nil
	}

	reloaded, err := LoadHub(a.fs, hubPath)
	if err != nil {
		return true, fmt.Errorf("post-action verify (reload): %w", err)
	}
	stillThere := branchKeyForPath(reloaded.Config.Branches, hubPath, action.WorktreePath) != ""
	if exists != stillThere {
		return true, fmt.Errorf("post-action verify: hop.json mismatch (exists=%v, present=%v)", exists, stillThere)
	}
	return true, nil
}

// verifyGitdirHealthy checks that wtPath/.git resolves to an existing
// gitdir target. Symmetric with Planner.gitdirStale's negation.
func verifyGitdirHealthy(fs afero.Fs, wtPath string) error {
	gitPointer := filepath.Join(wtPath, ".git")
	info, err := fs.Stat(gitPointer)
	if err != nil {
		return fmt.Errorf("stat .git: %w", err)
	}
	if info.IsDir() {
		return nil
	}
	content, err := afero.ReadFile(fs, gitPointer)
	if err != nil {
		return fmt.Errorf("read .git: %w", err)
	}
	target := trimGitdirLine(string(content))
	if target == "" {
		return fmt.Errorf(".git is not a gitdir pointer")
	}
	if _, err := fs.Stat(target); err != nil {
		return fmt.Errorf("gitdir target %s missing: %w", target, err)
	}
	return nil
}

func trimGitdirLine(s string) string {
	for _, line := range splitLines(s) {
		const prefix = "gitdir:"
		if len(line) > len(prefix) && line[:len(prefix)] == prefix {
			return trimSpace(line[len(prefix):])
		}
	}
	return ""
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\r' || s[0] == '\n') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\r' || s[len(s)-1] == '\n') {
		s = s[:len(s)-1]
	}
	return s
}

// branchFromHubByPath returns the branch key (or hopspaceBranch) whose
// path matches wtPath, or empty if hop.json doesn't reference it.
func branchFromHubByPath(fs afero.Fs, hubPath, wtPath string) string {
	hub, err := LoadHub(fs, hubPath)
	if err != nil {
		return ""
	}
	for name, b := range hub.Config.Branches {
		if absHubBranchPath(hubPath, b.Path) == wtPath {
			if b.HopspaceBranch != "" {
				return b.HopspaceBranch
			}
			return name
		}
	}
	return ""
}

func branchKeyForPath(branches map[string]config.HubBranch, hubPath, wtPath string) string {
	for name, b := range branches {
		if absHubBranchPath(hubPath, b.Path) == wtPath {
			return name
		}
	}
	return ""
}
