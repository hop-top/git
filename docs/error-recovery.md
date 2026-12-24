# Error Recovery in git-hop

## Overview

git-hop includes a robust 3-layer error handling and recovery system to gracefully handle failures and inconsistent states. This system ensures that partial failures don't leave your repository in a broken state, and provides clear paths to recovery when issues occur.

### The Three Layers

1. **Detection Layer** - Validates state before operations and detects partial artifacts
2. **Transaction Layer** - Multi-step operations with automatic rollback on failure
3. **Recovery Layer** - Cleanup handlers and enhanced error messages with fix instructions

## Common Scenarios

### Orphaned Directories

**What happened:** A directory exists in `hops/` but is not registered in the hopspace configuration.

**Symptoms:**
- Directory exists but `git hop list` doesn't show it
- Attempting to create a worktree with the same name fails

**Example:**
```bash
$ git hop add feature-x
Error: Cannot create worktree due to state issues:
  OrphanedDirectory at /path/to/hops/feature-x: Orphaned directory exists but is not registered in hopspace config

Run 'git hop doctor --fix' to resolve these issues
```

**Resolution:**
```bash
# Let doctor diagnose it; --fix removes the directory only if it is empty
git hop doctor --fix

# A worktree git has registered: record it in hop.json
git hop repair

# Anything else with something in it: keep what you need, then delete it
rm -rf hops/feature-x
```

Doctor never removes a directory with anything in it, and never a
worktree git has registered, whatever is in it.

### Stale Git Metadata

**What happened:** Git's worktree metadata references a directory that no longer exists.

**Symptoms:**
- `git worktree list` shows a path that doesn't exist
- Cannot create a new worktree at that location

**Example:**
```bash
$ git hop doctor
=== Checking Worktree State ===
Found 1 orphaned git worktree references
  - /path/to/hops/old-feature
```

**Resolution:**
```bash
# Prune stale references
git hop doctor --fix

# Or use git directly
git worktree prune
```

### Retry After Failure

**What happened:** A `git hop add` command failed partway through, leaving partial state.

**Symptoms:**
- Command failed with an error
- Subsequent retry attempts also fail

**Example:**
```bash
# First attempt fails
$ git hop add feature-y
Error: Failed to create worktree: permission denied

# Retry succeeds automatically
$ git hop add feature-y
Adding branch feature-y...
Successfully added branch feature-y
```

**How it works:** git undoes a checkout that fails, so nothing is in the way of a retry. A failure after the checkout leaves the worktree, and the retry [finishes it](#interrupted-add).

### Interrupted Add

**What happened:** `git hop add` was ended before it was done: Ctrl-C, a
`kill`, a closed terminal, a crash or a power loss.

**What is left:** the branch and, once git has checked it out, the worktree,
with whatever had been copied, installed or written by a hook. Nothing in it is
removed, and `hop.json` does not record it yet. (Interrupted during its own
checkout, git removes the worktree itself; the branch stays. Some of the folder
can be left over: the next add moves it to the trash, whole, says where, and
creates the worktree. When it cannot be moved, as to another volume, add is
refused and it stays.)

**Resolution:** run the same command again.

```bash
$ git hop add feature-y
Adding branch feature-y...
^C
$ echo $?
130
$ git hop add feature-y
Adding branch feature-y...
Finishing the worktree an interrupted add left at /path/to/hops/feature-y
```

The second run goes through the steps after the checkout again and leaves what
is done alone:

- files a killed checkout did not write are checked out; a file that is there
  is never overwritten, and a warning names those that differ from the branch.
  What you staged stays staged, deletions too, and a warning names the files
  left out for it
- tracked files deleted after the checkout stay deleted, and a warning names
  them
- ignored files that are missing are copied, each entry whole
- an install that did not finish runs again
- a `.env` with lines git-hop did not write, a changed `HOP_PORT_*` or
  `HOP_VOLUME_*` value among them, is moved to the trash, with a warning,
  before the environment set-up writes a new one. When it cannot be moved it
  stays, and the environment is not set up
- `post-worktree-add` runs again; `pre-worktree-add` does not
- the base branch comes from this run's start-point, and `--task` from its
  flag, so repeat the flags. `--from` must name the commit the branch is at

The worktree must be on its branch: with another one checked out in it, add is
refused until you switch back.

Until then `git hop doctor` reports the worktree and names the command, and
`git hop repair` leaves it out of `hop.json`: neither can finish it. `git hop
remove <branch>` drops it instead.

The mark that says a worktree is unfinished is kept in git's own directory for
it, so it is gone once the worktree is removed, and a worktree you make there
with `git worktree add` is not taken for one. During the checkout that is git's
lock of the worktree, with a reason of its own; git before 2.33 cannot set it,
and there a checkout that was killed has to be removed by hand (`git worktree
remove -f -f <path>`).

**Exit status:** 128 and the signal's number, 130 for Ctrl-C and 143 for
`SIGTERM`. A few steps take a moment to remove their temporary files first; a
second Ctrl-C ends those at once too.

A second add of the branch is refused while the first one runs. A command that
outlives a killed git-hop (`kill <pid>`), git, an install or a hook, is not
covered, as for [dependency installs](./dependency-sharing.md): stop it before
you add again. Only a git still checking out is noticed, and add refused until
it has ended.

Where the add cannot be locked (a filesystem without file locks, a state
directory that cannot be written), it warns and goes on: do not add the same
worktree twice at the same time.

`git hop remove` can create the default branch's worktree again, when `current`
pointed at the one removed. Interrupted there, the removal is complete and
recorded; `git hop add <default-branch>` finishes the new worktree.

### Config Lock Left Behind

**What happened:** git locks a repository's config by creating `config.lock`
beside it. A git command that dies can leave the file, and every later write
of the config fails. git-hop waits 10s for the lock, then gives up.

**Symptoms:**
```bash
$ git hop add feature-x
fatal: Failed to create worktree: failed to create worktree: could not lock config file /path/to/hub/config: /path/to/hub/config.lock was in the way for 10s
hint: another git command is writing the config, or one died; once none is, delete '/path/to/hub/config.lock'
```

**Resolution:** make sure no git command is still running on the repository,
delete the file the hint names, and run the command again. git-hop does not
delete it: it cannot tell a dead writer from a slow one.

What a failed command leaves:

- `git hop add` of a new branch that gets an upstream makes no branch while
  the lock is there. If another program takes the lock just as git writes,
  the branch is deleted again, since its upstream could not be written. If
  another program checked that branch out or moved it in the meantime, the
  branch is kept and the error says so, with where it stands; set its
  upstream with `git branch --set-upstream-to`, or delete it yourself. git
  may have written part of `branch.<name>.*`; the next creation of the branch
  writes over it.
- `git hop add` of a new branch that gets no upstream (from a local branch,
  say) writes no config, so the lock does not stop it.
- `git hop add --from` of an existing branch may leave it already moved
  forward to the start-point. No commit is lost.
- `git hop move` renames nothing when the lock is there as it starts.
- `git hop remove` and `git hop merge` still delete the branch, and git keeps
  its `branch.<name>.*` settings in the config. They wait for the lock once per
  run, however many branches they delete.

A command killed while git-hop waits for the lock has made no branch. git makes
a branch before it writes the upstream, so a command killed while `git branch`
runs, or between a refused write and the deletion that follows it, can leave
the branch without its upstream, as `git worktree add -b` does. A git new
enough to wait for the lock itself (`core.configLockTimeout`) does that waiting
while `git branch` runs.

### Config Mismatches

**What happened:** The hub and hopspace configurations have diverged.

**Symptoms:**
- Branch exists in hub but not in hopspace (or vice versa)
- Path mismatches between hub and hopspace

**Example:**
```bash
$ git hop doctor
=== Checking Worktree State ===
ConfigMismatch: Branch 'feature-z' exists in hub but not in hopspace
```

**Resolution:**
```bash
# Review and fix manually
# The doctor command will identify which branches are out of sync
# You can either add the missing branch or remove it from the hub
```

## Using Doctor Command

The `git hop doctor` command is your primary tool for diagnosing and fixing state issues.

### Check for Issues

```bash
git hop doctor
```

This will:
- Check if you're in a hub
- Validate worktree state
- Detect orphaned directories
- Detect stale git metadata
- Check for config mismatches
- Verify dependencies (if configured)

### Auto-Fix Issues

```bash
git hop doctor --fix
```

This will automatically fix issues that can be safely resolved:
- Remove empty orphaned directories under `hops/`
- Prune stale git worktree metadata
- Clean up broken dependency symlinks (e.g., node_modules, vendor)
- Prune orphaned worktree and hub entries from the state file
- Drop the current hub's `hop.json` branch entries whose worktree directory is
  gone — the rows `git hop status` reports as `Missing`

**Safety:** The doctor command never removes a directory with anything in it, nor a worktree git has registered. It reports them for you to resolve: `git hop repair` records a registered worktree in `hop.json`.

Before rewriting `hop.json`, doctor snapshots it to
`$XDG_STATE_HOME/git-hop/repair/<hub>/backups/repair-<timestamp>Z` (outside
the hub; see [Where repair keeps its state](./04-commands.mdx#where-repair-keeps-its-state)),
so the change can be reverted with `git hop repair --undo <id>`. Only the hub you run doctor from is touched;
use `git hop prune` to sweep every hub registered in state.

## Error Types Reference

### OrphanedDirectory
A directory exists in `hops/` but is not registered in the hopspace configuration.

**Auto-fixable:** Only when empty. A worktree git has registered is never removed
(`git hop repair` records it); any other directory with something in it is left
for you.

**Manual fix:**
```bash
git hop repair                 # a registered worktree: record it
rm -rf hops/<directory-name>   # anything else, once nothing in it is needed
```

### PartialWorktree
Git metadata for a worktree exists, but the directory is missing or incomplete.

**Auto-fixable:** Yes

**Manual fix:**
```bash
git worktree prune
```

### OrphanedGitMetadata
Git knows about a worktree, but the directory doesn't exist.

**Auto-fixable:** Yes

**Manual fix:**
```bash
git worktree prune
```

### ConfigMismatch
The hub and hopspace configurations have diverged.

**Auto-fixable:** No

**Manual fix:** Review the output and manually add or remove branches as needed.

## Transaction Behavior

`git hop add` works in this order:

1. **Pre-flight validation** - Check for existing state issues
2. **Create worktree** - git undoes a checkout that fails
3. **Set up** - Ignored files, environment, dependencies, `post-worktree-add`;
   a failure here only warns
4. **Record** - State and `current`, then `hop.json`

A worktree that is there and not in `hop.json`, because a step after the
checkout failed or the run was cut off, is
[finished by the next add](#interrupted-add) of the same branch:

```bash
$ git hop add feature-a
fatal: Failed to add branch to hub: no space left on device

# Free up disk space, then
$ git hop add feature-a
Finishing the worktree an interrupted add left at /path/to/hops/feature-a
```

## Best Practices

### 1. Run Doctor Regularly

Add `git hop doctor` to your workflow, especially after:
- Failed commands
- Manual file operations
- System crashes

### 2. Let Transactions Work

If a command fails, try running it again. The transaction system will clean up and retry.

### 3. Use --fix Wisely

The `--fix` flag is safe, but review the output first:
```bash
# Check what needs fixing
git hop doctor

# Review the issues, then fix
git hop doctor --fix
```

### 4. Keep Configs in Sync

If you manually edit worktrees or configs:
```bash
# Verify everything is consistent
git hop doctor

# Fix any mismatches
git hop doctor --fix
```

## Implementation Details

For developers interested in the implementation, see the [error recovery implementation plan](plans/error-recovery.md).

The system consists of:
- `/internal/hop/errors.go` - Error types and parsing
- `/internal/hop/validator.go` - State validation logic
- `/internal/hop/cleanup.go` - Cleanup handlers
- `/internal/hop/transaction.go` - Transaction framework
- `/cmd/add.go`, `/cmd/remove.go`, `/cmd/doctor.go` - Command integration

## Limitations

### What Can't Be Auto-Fixed

1. **Uncommitted changes** - Directories with uncommitted work are never removed automatically
2. **Config mismatches** - Requires manual review to determine correct state
3. **Permission errors** - System-level issues need manual intervention

### Edge Cases

1. **Concurrent operations** - Running multiple `git hop` commands simultaneously is not supported
2. **External modifications** - Changes made outside git-hop (direct git commands) may require `doctor --fix`
3. **Network failures** - Operations requiring network access (clone, fetch) don't have automatic retry

## Getting Help

If you encounter an issue that `git hop doctor --fix` can't resolve:

1. Run `git hop doctor` and review the output
2. Check this documentation for your specific scenario
3. File an issue at [hop.top/git/issues](https://github.com/hop-top/git/issues) with:
   - The command you ran
   - The error message
   - Output of `git hop doctor`
   - Steps to reproduce
