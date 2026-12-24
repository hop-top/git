# Dependency Sharing Across Worktrees

## Overview

git-hop's dependency sharing feature eliminates the need to install dependencies separately in each worktree. Instead, dependencies are installed once per lockfile version and shared across all branches with identical lockfiles through links.

This provides:
- **Space savings** - One installation per lockfile instead of per branch
- **Time savings** - No reinstall when switching to a branch with the same lockfile
- **Multi-PM support** - Handles repos with multiple package managers (npm + Go + pip, etc.)
- **Atomic updates** - Different lockfile versions coexist safely

## How It Works

### Storage Structure

Dependencies are stored once per hopspace, in `<hopspace>/deps/`. A default
clone keeps its hopspace in the hub, so that is `<hub>/deps/`; a `--global`
clone keeps it in the data home, so that is `$GIT_HOP_DATA_HOME/<org>/<repo>/deps/`:

```
<hopspace>/
├── deps/
│   ├── abc123/node_modules/    # Hash of package-lock.json
│   ├── abc123/node_modules.git-hop.json  # Entries the install was made with
│   ├── def456/node_modules/    # Different lockfile version
│   ├── 789ghi/vendor/          # Hash of composer.lock
│   ├── .registry.json          # Tracks which branches use which deps
│   ├── .installing/            # Records of unfinished installs
│   ├── .local/                 # Lockfiles whose installs stay in the worktree
│   └── .locks/                 # See Concurrent runs
└── hop.json
```

Each install sits in a directory named like the one it stands in for
(`node_modules`, `vendor`, `vendor/bundle`), under a directory named by the
lockfile hash. Node needs this: it resolves a package's imports from the
package's real path, symlinks followed, by looking in each directory named
`node_modules` above it. An install in a directory named anything else could
not import its own packages from one another (`ERR_MODULE_NOT_FOUND` from
inside the store, e.g. under vitest).

Beside each install, `<DepsDir>.git-hop.json` records the entries the
install had when it was made. An install missing any of them is damaged
(see [Emptying a worktree's node_modules](#emptying-a-worktrees-node_modules)).
Entries added later, such as a tool's cache, do not count.

### Worktree Links

Each worktree's `node_modules` (or other deps directory) is a real
directory holding one link per entry of the shared install:

```
<hub>/hops/feature-xyz/node_modules/
├── .git-hop-links        # the install linked into, and the files copied from it
├── .package-lock.json    # copied from the install
├── .bin/                 # real directory
│   └── vite -> <hopspace>/deps/abc123/node_modules/.bin/vite
├── @types/               # real directory, one link per scoped package
│   └── node -> <hopspace>/deps/abc123/node_modules/@types/node
├── react -> <hopspace>/deps/abc123/node_modules/react
├── vite -> <hopspace>/deps/abc123/node_modules/vite
└── .vite/                # this worktree's own tool cache
```

- **Packages** directly in the install are linked by name.
- **Scopes** (`@scope/`) and **`.bin`** are real directories with one link
  per package or command, so a package manager adding to them writes into
  the worktree.
- **Hidden files** directly in the install (npm's `.package-lock.json`,
  yarn's `.yarn-integrity` or `.yarn-state.yml`) are copied, never linked:
  package managers rewrite them in place, which through a link would write
  into the install every worktree uses. With its state file copied,
  `yarn install` in a worktree finds it up to date and leaves the links
  alone.
- **Other hidden entries** (tool caches such as `.cache`, `.vite`) are not
  linked: each worktree keeps its own. One the install already has, such as
  a client a `postinstall` step generated, is still found by the packages
  in the install, which resolve from their real paths in the store.

Emptying a worktree's `node_modules` therefore removes its links, never
the install: `npm ci` or `rm -rf node_modules/*` in one worktree leaves
every other worktree working. Writing a file inside a linked package
directory still writes into the install.

git-hop only ever replaces or removes, in a worktree's `node_modules`, the
links into the store and the files it copied there. Anything else in it
(a tool's cache, a link made by `npm link`) belongs to the worktree and is
kept when the worktree is relinked to another install.

Node resolves every package through its real path in the store, so
packages find their dependencies, siblings and peers in the install, for
CommonJS and ES modules alike. `--preserve-symlinks` works too: every
entry of the install has a link in the worktree.

### Installs that stay in the worktree

Package managers link some dependencies instead of copying them into
`node_modules`: `file:` directories, `link:` dependencies and workspace
packages. Those links are relative, and a relative link resolves from the
directory it sits in. Moved into the store, it would resolve from the store,
not the worktree; and shared, every worktree would get the workspace
packages of the worktree that installed it.

So after each install, git-hop looks for links in the new `node_modules`
that lead out of it by a relative path, or into the worktree by any path.
An install with one stays in the worktree that made it (a local install):
nothing is moved to the store, and `node_modules` is a real directory
holding a `.git-hop-local` file with the lockfile hash. This works the same
for every package manager, including custom ones. Each worktree then
resolves exactly what running the package manager there would give: its
own workspace packages, and `file:` paths relative to its own location,
even where that path does not exist.

The cost is one full install per worktree for such repositories.

pnpm installs always stay in the worktree, recognised by the
`node_modules/.modules.yaml` pnpm writes. pnpm refuses to install through a
link to a directory outside the project (`ERR_PNPM_UNSAFE_MODULES_DIR`), and
it already shares package files between projects through its own
content-addressable store, so a shared `node_modules` would gain little.

- `git hop doctor` accepts a local install marked for the current lockfile,
  and `--fix` leaves it alone.
- One marked for an older lockfile is a warning; the next install refreshes
  it in place, where the package manager updates it.
- `npm ci` removes the marker with the rest of `node_modules`. An unmarked
  install that could not be shared anyway is a warning too, and the next
  install (or `doctor --fix`) marks it again. An unmarked `node_modules`
  that could be shared is still reported as a local folder.
- A worktree linked to a store install with such links, or to a pnpm
  install, made by an earlier release, is an error: `doctor --fix` gives the worktree its own install,
  and `git hop env gc` removes the store install once nothing links to it.

### Python virtual environments

A virtual environment holds absolute paths (in its scripts) and, after an
editable install, its worktree's own project. It is never moved to the store
or linked into another worktree: any install with a `pyvenv.cfg`, whatever
the package manager, is a local install, handled as above.

**pip** (`requirements.txt`): git-hop creates `venv/` in the worktree, with
`python3` or else `python`, and runs the install command with it activated.
An [install command override](#install-command-overrides) runs the same way,
and a `pip` from outside a virtual environment refuses to run. git-hop
writes a `pip.conf` (`pip.ini` on Windows) into the `venv/` it makes, which
unsets `target`, `prefix`, `root` and `user` from your own pip configuration;
the rest of it, such as a private index, still applies. A file named by
`PIP_CONFIG_FILE` is read after it, so what that file sets wins. Without a
`requirements.txt`, nothing is created or installed, even with a `setup.py`.
`pip` does not remove packages dropped from `requirements.txt`; delete
`venv/` to rebuild it.

**uv** (`uv.lock`): git-hop runs `uv sync --frozen`, which creates `.venv/`
in the worktree. Packages are shared by uv's own cache, which clones or
hard-links them into each environment. `uv.lock` wins over a
`requirements.txt` or `setup.py` in the same folder. As for every package
manager, only a lockfile at the worktree root is detected.
`UV_PROJECT_ENVIRONMENT`, relative or absolute, is honoured when it resolves
to a directory inside the worktree. Set to anything else, the worktrees would
share one environment, so git-hop warns and leaves uv to you. A custom
package manager named `uv` replaces the built-in definition, and with it the
handling of `UV_PROJECT_ENVIRONMENT` and of `UV_PYTHON`.

The install command, overrides included, runs with the worktree's own
environment activated, so `uv pip install` and `uv sync --active` stay in it.

**Settings not passed on.** pip and uv installs do not see variables that
send them to another environment or project: `VIRTUAL_ENV`, `CONDA_PREFIX`,
`PYTHONHOME`, `PIP_TARGET`, `PIP_PREFIX`, `PIP_ROOT`, `PIP_USER`,
`PIP_PYTHON`, `UV_PROJECT`, `UV_WORKING_DIR` (and `UV_WORKING_DIRECTORY`),
`UV_NO_PROJECT`, `UV_SYSTEM_PYTHON`, `UV_PIP_SYSTEM_PYTHON` and
`UV_BREAK_SYSTEM_PACKAGES`; nor a `UV_PROJECT_ENVIRONMENT` that is not a
directory inside the worktree. `UV_PYTHON` picks the Python of the
environment and is not passed on as is: see
[Python installs and `UV_PYTHON`](package-manager-overrides.md#python-installs-and-uv_python).
Settings in uv's configuration files are not overridden.

A virtual environment git-hop did not create (no `.git-hop-local`, not
linked into the store) is yours: git-hop does not install into it, report it
or replace it. To hand it back to git-hop, remove it. `git hop add` never
copies a virtual environment into the new worktree.

An install that was interrupted stays git-hop's: the store records it until it
finishes, `doctor` warns that it did not, and the next install runs again.

git-hop cannot tell that you have since finished or replaced that environment
yourself. The next install still runs the exact install command there, and
`uv sync --frozen` removes what you added, such as extras. With `UV_PYTHON`
naming another version, the whole environment is replaced, one you re-made by
hand included. To keep yours, delete `<hopspace>/deps/.installing/` first. Removing a worktree, or adding
one at the same path, drops its records.

Without `python3`/`python` or `uv` in `PATH`, git-hop warns and skips that
install; the command still succeeds. If `python3` is there but cannot create
an environment, `python` is tried.

Earlier releases kept pip's `venv/` in the store and linked it into every
worktree with the same `requirements.txt`, so they shared one environment.
`git hop doctor` reports such worktrees, `doctor --fix` gives each its own,
and `git hop env gc` removes the store copy once nothing links to it. Where
`uv.lock` has since taken over from a `requirements.txt` still there,
`doctor` reports the leftover `venv/` links and `--fix` removes them.

### Installs from earlier releases

Earlier releases named each install after the directory and the hash,
`deps/node_modules.abc123/`, holding the packages directly. Node cannot
resolve from that layout, so those installs are no longer reused:

- `git hop add` installs into the current layout once per lockfile, even
  when an old install for the same lockfile exists. Links other worktrees
  hold into the old install are left alone.
- A worktree still linked to an old install is relinked by its next install
  (`git hop env start`) or by `git hop doctor --fix`, and only once the
  install in the current layout is in place: if the install fails, the
  worktree keeps its old link. The old install itself is never written.
- `git hop doctor` reports such links as warnings.
- `git hop env gc` removes an old install once no worktree of any hub
  git-hop records links into it.

### Single links from earlier releases

Earlier releases linked a worktree's `node_modules` to the install as a
whole (`node_modules -> <hopspace>/deps/abc123/node_modules`), so `npm ci`
there emptied the install for every worktree. `git hop doctor` warns about
such a link to the current install
(`node_modules is a single link to shared install abc123/node_modules`).
The next install (`git hop env start`) or `git hop doctor --fix` replaces
the link with the per-entry layout, into the same install:

- nothing is reinstalled when the install is intact;
- the install is only read, never written;
- if laying the links fails, the single link is put back.

A single link to an install that is damaged, or for an older lockfile, is
replaced the same way once the right install is in place.

### Stores from earlier releases

Earlier releases put the store of a hub whose path was longer than the data
home at `$GIT_HOP_DATA_HOME/<end of the hub path>/deps/`: the hub path with
as many leading characters dropped as the data home path has. Worktrees that
link there keep working until relinked, as above; their installs are not
reused, and nothing there is written. New installs go to `<hopspace>/deps/`.

Hubs whose paths end the same way could share one old store, so an old
store is only unused once no worktree of any hub git-hop records links
into it. `git hop doctor` lists those stores with their size, and
`git hop env gc` removes them (`--dry-run` lists them without removing
anything). A store any worktree still links into is kept.

### Lockfile Hashing

Dependencies are identified by the SHA256 hash (first 6 characters) of the
lockfile. The registry keys each install by its path under the store:

```json
{
  "abc123/node_modules": {
    "lockfileHash": "abc123",
    "lockfilePath": "package-lock.json",
    "usedBy": ["main", "feature-x"],
    "lastUsed": "2026-02-02T10:30:00Z",
    "installedAt": "2026-01-15T09:00:00Z"
  }
}
```

## Supported Package Managers

git-hop includes built-in support for common package managers:

| Package Manager | Detect File | Lockfile | Deps Dir |
|----------------|-------------|----------|----------|
| npm | package.json | package-lock.json, npm-shrinkwrap.json | node_modules |
| pnpm | pnpm-lock.yaml | pnpm-lock.yaml | node_modules (per worktree, never shared) |
| yarn | yarn.lock | yarn.lock | node_modules (none with Plug'n'Play) |
| Go | go.mod | go.sum | vendor |
| pip | requirements.txt, setup.py | requirements.txt | venv (per worktree, never shared) |
| uv | uv.lock | uv.lock | .venv (per worktree, never shared) |
| cargo | Cargo.toml | Cargo.lock | target (per worktree, never shared; see [Cargo](#cargo-target)) |
| composer | composer.json | composer.lock | vendor |
| bundler | Gemfile | Gemfile.lock | vendor/bundle |

Multiple package managers are supported in a single repository (e.g., Go backend + React frontend).

For JavaScript, the store shares `node_modules`, so sharing applies to
package managers that install one: npm, yarn 1, and yarn 2+ with
`nodeLinker: node-modules` in `.yarnrc.yml`. pnpm installs stay in each
worktree (see [Installs that stay in the worktree](#installs-that-stay-in-the-worktree)).

### Yarn Plug'n'Play

Yarn 2+ installs through Plug'n'Play by default: it writes `.pnp.cjs` in
the worktree and no `node_modules`. There is nothing for the store to share,
so each worktree runs its own `yarn install` (yarn's cache still dedupes the
package archives), and git-hop expects no `node_modules`: a worktree with a
`.pnp.cjs` (or `.pnp.js`) and no `node_modules` is set up, and `doctor` has
nothing to report for it. A worktree whose install has not run yet is
reported missing, and `doctor --fix` runs it. To share installs between
worktrees instead, set `nodeLinker: node-modules`.

### Cargo `target/`

`target/` is the build output of one worktree, not an install. git-hop runs
`cargo fetch`, which fills Cargo's own source cache (shared by every
project) and writes nothing in the worktree. `target/` is never linked into
the store, moved or deleted, and `doctor` and `env gc` leave it as it is.
That holds for the `target/` of a project below the root (`rs/target/`) too.

With [`hop.add.cloneCargoTarget`](configuration.md#hopaddclonecargotarget)
set (off by default), `git hop add` also clones the `target/` of the
worktree the new one was created from, or the default branch's, copy-on-write
into the new one. What is in a `target/` runs in the builds that reuse it:
see [What a source is trusted with](configuration.md#what-a-source-is-trusted-with). Dependencies already compiled are
reused; the project's own crates compile again, because their sources are
newer than the clone. The clone takes disk space only for what a build
later rewrites, and each worktree keeps its own `target/`, so builds never
wait on each other.

An earlier release could leave `target` as a link into the deps store (an
interrupted `cargo fetch`, then `doctor --fix`), so that every worktree so
linked built into one folder. `git hop doctor` reports such a link as an
error, and `--fix` removes the link only; the folder it led to is not
touched by `--fix`.

## Automatic Dependency Setup

When you create or switch to a branch, git-hop automatically:

1. Detects package managers in the worktree
2. Computes the hash of each lockfile
3. Checks if dependencies are already installed for that hash
4. If installed: links each entry of the shared install into the worktree
   (see [Worktree Links](#worktree-links))
5. If not installed: installs in the worktree, moves the install to shared
   storage, then links its entries; an install that cannot be shared stays
   in the worktree (see [Installs that stay in the worktree](#installs-that-stay-in-the-worktree))

No manual intervention required!

### Concurrent runs

One run at a time installs into a worktree's dependency directory. It holds
a lock from before it reads the directory until the install is in the store
and linked. Other worktrees, and other package managers in the same
worktree, install in parallel.

A second run that needs a locked directory prints what it is waiting for and
waits up to 10 seconds. If the first run is still going, it leaves those
dependencies to it and goes on.

#### Worktrees with the same lockfile

One run makes a shared install. Other worktrees that need it while it is
being made print that they are waiting, then link the result without
installing. That line goes to stderr in every output mode, `-q` and `--json`
included. The wait lasts as long as the install, up to 10 minutes
([`hop.deps.waitTimeout`](configuration.md#hopdepswaittimeout)); Ctrl-C ends
it, and leaves the worktree unfinished: run the same `git hop add` again to
[finish it](./error-recovery.md#interrupted-add). A run that gives up does not install,
leaves the worktree's dependency directory as it was and says so: once the
other run has finished, `git hop doctor --fix` sets it up. It does not wait
for that install a second time: a later step of the same command, such as the
new worktree's environment start, gives up at once.

If the install fails or its run is killed, a waiting run makes it instead.
Waiting runs take that over one at a time, so an install that always fails
is tried once by each of them.

Installs that [stay in the worktree](#installs-that-stay-in-the-worktree)
are not waited for. pnpm, pip and uv installs are known to stay there, so
several worktrees install them at once. Others, such as workspaces, are only
known to once a first install has finished: runs waiting for it then install
together, and later ones do not wait.

An install appears in the store only once complete: it is moved in beside
its place (`node_modules.new-<number>`) and renamed, after the record of its
entries. A failed install writes nothing to the store, and a present,
complete install is never replaced or removed by another. A damaged one being
replaced is first set aside (`node_modules.old-<number>`). An install that
cannot be moved into the store stays in its worktree, with a warning.

| Command | While another run installs |
|---------|----------------------------|
| `git hop add` | Waits (same lockfile: up to 10 minutes by default; same directory: 10 seconds), then links. If it gives up, warns which managers it left and finishes the add, without reporting the dependencies installed or publishing `deps.installed` |
| `git hop env start` | Waits the same way. If it gives up, warns and starts the environment without reporting the dependencies ready |
| `git hop doctor` | Does not wait. Warns that an install is running in a locked directory, or that a damaged shared install is being repaired; exit status 0 |
| `git hop doctor --fix` | Waits the same way before repairing. If it gives up, leaves it. A broken one left this way is not fixed (exit status 1); a warning stays a warning |
| `git hop env gc` | Does not wait for installs. Keeps the shared installs they are making, waiting for or linking and lists them as `kept` |

When `doctor` could not check or repair a directory for a lock, its last
line says how many and why, and it does not call the installation healthy.
`--fix` does not count a repair that another run made while it waited.

A lock that cannot be checked, such as a lock file another user left that
you may not open, leaves that one directory alone: `add`, `env start` and
`doctor --fix` warn and go on with the rest. `doctor` says it cannot check
it, and `doctor --fix` and its `--dry-run` exit 1. Remove the file named in
the warning once no run is using it.

While `env gc` removes installs, a run setting up dependencies waits for it
the same way. An `env gc` that cannot get the store keeps every orphaned
install, and one that cannot tell whether an install is in use, such as
another user's lock it may not open, keeps that one and says why.

A run that waited reads the lockfile again, so it installs what is there
now.

The locks are operating-system file locks in `<hopspace>/deps/.locks/`. A
run that is killed holds nothing; its install stays recorded as unfinished,
and the next run makes it again. A package manager that outlives a killed git-hop is not covered: stop it
before running git-hop again.

On a filesystem without file locks, as some NFS, SMB and FUSE mounts are,
dependency installs warn once and go on without these locks: do not run two
commands on the repository at the same time. Other parts of git-hop that
lock their files, such as `add` recording the new branch in `hop.json`,
still fail there.

Without file locks, two runs with the same lockfile both install; neither
removes or replaces the complete install the other put in the store.

`doctor --fix` does not move a hopspace to its `hop.dataLayout` path while
one of these locks is held or cannot be checked: it says so and leaves it. A
run that starts between that check and the move is not stopped.

### The registry under concurrent runs

A run changes `.registry.json` by reading it again, applying its own changes
and renaming a complete copy over it, under `.locks/registry.lock`. It holds
that lock for the write alone, never across an install, a prompt or a walk
over worktrees, so runs keep each other's entries and a reader never sees
half a file. The registry lock comes after every install lock, and nothing
is locked while it is held. Without file locks the file is still replaced
whole, but runs writing at once can lose entries.

A registry that does not parse is read again after a moment, as an earlier
release writes it in place. One that still does not, such as one a crash cut
short, is read as empty, with a warning. The next run that writes it keeps
the old file as `.registry.json.unreadable.<n>`, the last three of them; a
file with nothing in it is not kept. Which worktrees use which install is
read from their links again, and installs are found in the store; when each
was made and last used, and from which lockfile, is lost.

### Installs the registry does not record

`git hop env gc` looks in the store as well as in the registry, so an install
with no entry (an entry an earlier release lost, or a run that died before
recording it) is listed and removed like any other that no worktree links.
`git hop doctor` counts it too. In the store, an install is a folder under a
name git-hop writes (the six hex digits of a lockfile hash, or
`<dependency dir>.<hash>` as earlier releases named it); anything else there
is left alone, whatever it holds. git-hop's
own folders are no installs: `.locks/`, `.installing/` and `.local/`, and a
record (`<name>.git-hop.json`) whose install is not there.

A run killed while publishing an install leaves its folder behind, beside the
install's place: staged (`node_modules.new-<number>`) or set aside
(`node_modules.old-<number>`). `env gc` lists and removes these too, each by
itself and by the rules for any unrecorded install, and counts neither as part of a folder
above it (`vendor/bundle.new-<number>` is not composer's `vendor`).

A run may be making an install nothing records yet. It is kept while that
run holds its lock, and a folder is kept while any install inside it is
locked. Earlier releases take no locks and move an install into the store
before recording it, so an unrecorded install changed within the
last hour is kept too. Without file locks, one that was never finished is
kept however old it is.

Only the dependency directories of the configured package managers are
looked for: an unrecorded install of a manager since removed from the
configuration stays.

### Hubs sharing a hopspace

Two `--global` clones of one repository share a hopspace and its store. `git
hop env gc` and `doctor` count an install as used when a worktree of any such
hub links to it, whatever that worktree's lockfiles now are. The hubs are those
`state.json` and the shared hopspace's own `hop.json` record, so one missing
from either is still found.
[Removing a hub](04-commands.mdx#removing-a-hub) goes by the same two sources to
decide whether the hopspace stays.

When it cannot be told whether an install is used, it is kept and the reason
says why. Only hubs that could share the hopspace count: `--global` hubs of
the same repository. A broken hub of another one keeps nothing.

| Reason names | What to do |
|--------------|------------|
| Hubs that are gone | Move back a moved hub, reconnect a disk. For deleted hubs, run the dry run named, check its list, then run the command |
| A folder with no `hop.json` or repository | Move out anything needed and remove it. The hub then counts as gone |
| A hub with no `hop.json` that may hold a repository or worktrees | Do not remove it. Restore its `hop.json` |
| A hub that cannot be read | Repair its `hop.json` or make it readable |
| `state.json` or the hopspace's `hop.json` cannot be read, so hubs cannot be listed | Repair the file it names; do not delete it |
| A dependency folder that cannot be checked | Make it readable, or remove that worktree |

#### Gone hubs

The command named forgets every gone hub it covers, not only those in the
reason: a moved one, one on a disk that is not connected, one of another
repository with `--all`. Once forgotten, the links from its worktrees are not
seen, and the next `env gc` can delete what they point to. So run the dry run
first. A moved hub has to go back: its worktrees are recorded at the old place.

| Command named | When |
|---------------|------|
| `git hop prune`, run in this hub | The gone hubs are registered under this hub's repository ID |
| `git hop prune --all` | One is registered under another ID, as a clone of the same org and repo from another host is, or this hub is not in `state.json` |
| `git hop doctor --fix`, run in this hub | `state.json` does not record the hub |

#### A hub that lost its hop.json

A `--global` hub is its own bare repository: removing its folder loses every
commit that is nowhere else, and leaves its worktrees unusable. A folder
counts as holding a repository when anything in it is named `.git`, `HEAD`,
`objects` or `packed-refs`, or when it cannot be looked into.

Restore `hop.json` from a backup. `git hop init` does not rebuild it
correctly: the new file is not marked `--global`, and it takes `org` and
`repo` from the origin URL as `url.<base>.insteadOf` rewrites it.

Installs in the old layout can also be linked from hubs of other
repositories, so those are searched for through every worktree git-hop knows.
A folder there that cannot be read keeps the old-layout installs, and no
others. That search runs before the store is locked.

## Custom Package Managers

You can add custom package managers or override built-in ones in your global config:

```json
{
  "defaults": { ... },
  "packageManagers": [
    {
      "name": "bun",
      "detectFiles": ["bun.lockb"],
      "lockFiles": ["bun.lockb"],
      "depsDir": "node_modules",
      "installCmd": ["bun", "install", "--frozen-lockfile"]
    },
    {
      "name": "poetry",
      "detectFiles": ["poetry.lock"],
      "lockFiles": ["poetry.lock"],
      "depsDir": ".venv",
      "installCmd": ["poetry", "install", "--no-root"]
    }
  ]
}
```

Save this to `$XDG_CONFIG_HOME/git-hop/managers.json` (usually `~/.config/git-hop/managers.json` on Linux or `~/Library/Preferences/git-hop/managers.json` on macOS).

Custom package managers with the same `name` as built-in ones will override the built-in configuration.

## Install Command Overrides

You can customize the install command for package managers at three levels: **global** (default), **repository** (all branches), or **branch** (specific worktree). The lockfile detection and hashing remain unchanged - only the install command is overridden.

### Why Override Install Commands?

Different projects or branches may need different installation flags:
- Legacy projects requiring `--legacy-peer-deps`
- Experimental branches testing new package manager behavior
- Production builds using `--production` flag
- Projects with peer dependency conflicts requiring `--force`

### Resolution Hierarchy

Git Hop resolves install commands in this order (highest priority first):

1. **Branch-level** override in `hop.json`
2. **Repository-level** override in `hop.json`
3. **Global** package manager config (fallback)

### Repository-Level Overrides

Override install commands for **all branches** in a repository by editing the hopspace `hop.json` (the hub's own `hop.json`; `$GIT_HOP_DATA_HOME/<org>/<repo>/hop.json` for a hub cloned with `--global`):

```json
{
  "repo": {
    "uri": "github.com/myorg/myrepo",
    "org": "myorg",
    "repo": "myrepo",
    "defaultBranch": "main"
  },
  "packageManagers": {
    "npm": {
      "installCmd": ["npm", "install", "--legacy-peer-deps"]
    },
    "pnpm": {
      "installCmd": ["pnpm", "install", "--no-frozen-lockfile"]
    }
  },
  "branches": {
    "main": {
      "exists": true,
      "path": "/path/to/main"
    }
  }
}
```

Now all branches in this repository will use `npm install --legacy-peer-deps` instead of the default `npm ci`.

**Important**: The lockfile (`package-lock.json`) is still used for hashing and cache keys. Only the install command changes.

### Branch-Level Overrides

Override install commands for **specific branches/worktrees** in the same `hop.json`:

```json
{
  "repo": {
    "uri": "github.com/myorg/myrepo",
    "org": "myorg",
    "repo": "myrepo",
    "defaultBranch": "main"
  },
  "packageManagers": {
    "npm": {
      "installCmd": ["npm", "install", "--legacy-peer-deps"]
    }
  },
  "branches": {
    "main": {
      "exists": true,
      "path": "/path/to/main"
    },
    "feature-experimental": {
      "exists": true,
      "path": "/path/to/feature-experimental",
      "packageManagers": {
        "npm": {
          "installCmd": ["npm", "install", "--force"]
        }
      }
    }
  }
}
```

In this example:
- `main` uses: `npm install --legacy-peer-deps` (repo-level)
- `feature-experimental` uses: `npm install --force` (branch-level)
- Other branches use: `npm install --legacy-peer-deps` (repo-level)

### Lockfile Hashing Stays the Same

The lockfile is **always** used for dependency cache keys, regardless of install command overrides:

```
# Both use the same cached dependencies if package-lock.json is identical
main:        npm install --legacy-peer-deps  → abc123/node_modules/
feature-x:   npm install --force             → abc123/node_modules/  (same!)
```

The install command only affects **how** dependencies are installed when the cache key doesn't exist yet.

### Common Override Patterns

**Legacy peer dependencies** (entire repo):
```json
{
  "packageManagers": {
    "npm": {
      "installCmd": ["npm", "install", "--legacy-peer-deps"]
    }
  }
}
```

**Production builds** (specific branch):
```json
{
  "branches": {
    "production": {
      "packageManagers": {
        "npm": {
          "installCmd": ["npm", "ci", "--production"]
        }
      }
    }
  }
}
```

**Python with extra requirements** (specific branch):
```json
{
  "branches": {
    "ml-experiment": {
      "packageManagers": {
        "pip": {
          "installCmd": ["sh", "-c", "pip install -r requirements.txt -r requirements-ml.txt"]
        }
      }
    }
  }
}
```

**Complex shell commands** (using sh wrapper):
```json
{
  "packageManagers": {
    "npm": {
      "installCmd": ["sh", "-c", "npm ci && npm run postinstall"]
    }
  }
}
```

### Finding Your hop.json

The hopspace configuration is the hub's own `hop.json`. For a hub cloned
with `--global` (its `hop.json` has `"repo": {"mode": "global"}`) it is:
```
$GIT_HOP_DATA_HOME/<org>/<repo>/hop.json
```

Default `$GIT_HOP_DATA_HOME` locations:
- Linux: `~/.local/share/git-hop/`
- macOS: `~/Library/Application Support/git-hop/`
- Windows: `%LOCALAPPDATA%\git-hop\`

Example:
```
~/.local/share/git-hop/facebook/react/hop.json
```

## Garbage Collection

Over time, you may accumulate dependencies that are no longer used by any branch.

### Check for Orphaned Dependencies

```bash
git hop env gc --dry-run
```

Example output:
```
Running dependency audit...
  ✓ Scanned 3 worktrees
  ✓ Updated dependency registry

Orphaned dependencies:
  def456/node_modules  (last used: 7 days ago)  ~120MB
  jkl012/vendor        (last used: 2 days ago)   ~45MB

Total reclaimable: 165MB

(Dry run - no changes made)
```

### Clean Up Orphaned Dependencies

```bash
git hop env gc
```

This will:
1. Scan all worktrees to identify which dependencies are in use
2. Find dependencies not referenced by any branch
3. Calculate total space that can be reclaimed
4. Prompt for confirmation
5. Delete orphaned dependencies and update the registry

Use `--no-prompt` (or its equivalent `--force`) to skip the confirmation
prompt:

```bash
git hop env gc --no-prompt
```

Piping an answer also works (`echo y | git hop env gc`). If the prompt is
reached with nothing readable on stdin, the command exits `129` with a
`fatal:` message on stderr rather than quietly cancelling with exit `0`.

## Troubleshooting

### Doctor Command

The `git hop doctor` command checks for dependency issues:

```bash
git hop doctor
```

It detects:
- **Local folders** instead of links: a package manager installed into the
  worktree (`npm ci` or `npm install` there, see
  [npm and yarn in a worktree](#npm-and-yarn-in-a-worktree)) — error
- **Broken symlinks** pointing to missing dependencies — error
- **Missing dependencies** that should exist — error
- **Missing dependencies whose tool is not in `PATH`** — warning naming the
  tool. `--fix` skips any repair that needs a missing tool and carries on.
  A broken install that cannot be repaired for that reason is reported as
  `failed`, by `--fix --dry-run` too, and `doctor` exits 1
- **Links left by a superseded manager** (pip's, beside `uv.lock`) — error
- **Missing links into the shared install**: removed (`rm -rf node_modules/*`),
  dangling, or pointing elsewhere in the store — error
- **Damaged shared installs**: an install missing entries it was made
  with, e.g. emptied by `npm ci` through a single link — error
- **Single links** to the current shared install, made by an earlier
  release (see [Single links from earlier releases](#single-links-from-earlier-releases)) — warning
- **Links to unshareable store installs**: a store install with links out
  of it (`file:`, `link:`, workspace packages), or a pnpm install, made by
  an earlier release — error
- **Local installs for an older lockfile**, or not marked by git-hop but
  unshareable anyway — warning
- **Stale symlinks** pointing to old lockfile versions (a single link, or
  links per entry, into the install for an older lockfile) — warning

Stale symlinks are reported as warnings, not errors: the dependencies are
present and usable, they just predate the current lockfile, and the next
install refreshes them. A worktree that has only stale symlinks does not
make `doctor` report the installation as unhealthy.

### Go `vendor/`

Go's `vendor/` is not a regenerable cache — when a project uses it, it is
committed to git and materialised by `git checkout`. `doctor` therefore
inspects `vendor/` only when *vendor mode is active*: `vendor/` already
exists in the worktree **and** is not listed in `.gitignore`.

A repository that gitignores `vendor/`, or simply has no `vendor/`, has
opted out of vendoring. `doctor` reports nothing for it, and `doctor --fix`
never creates the directory. This is the same rule the worktree-create path
applies, so the two cannot disagree.

Note this applies to the Go package manager only. Other managers that also
install into `vendor/` (composer, bundler) treat it as a regenerable cache
and are audited normally.

Example output:
```
Dependencies Status:
  ✓ abc123/node_modules used by: main, feature-x
  ✓ 789ghi/vendor used by: main
  ⚠ jkl012/vendor orphaned (no branches use it) - run 'git hop env gc' to clean
  ✗ feature-y: broken symlink node_modules -> (missing abc999)
  ⚠ feature-z: has local node_modules (720MB) instead of symlink
  warn: main: stale symlink node_modules -> old123/node_modules (lockfile changed to abc456); refreshed by the next install

Recommendations:
  - Run 'git hop doctor --fix' to restore shared deps
  - Run 'git hop env gc' to reclaim 45MB from orphaned deps
```

### Auto-Fix Issues

```bash
git hop doctor --fix
```

This automatically repairs:

1. **Local folder instead of links:**
   - Removes the links into the store it still holds, and moves the rest
     to git-hop's trash (safe, recoverable)
   - Installs to shared storage if the hash doesn't exist
   - Links each entry of the shared install

2. **Broken symlink** (links into an install that is gone):
   - Removes the broken links
   - Installs dependencies to shared storage
   - Links each entry of the new install

3. **Stale symlink** (links into the install for an older lockfile):
   - Installs new version to shared storage (if needed)
   - Replaces the links into the old install with links into the new one,
     keeping the worktree's own entries (tool caches)
   - Old version becomes orphaned (cleaned by GC later)

4. **Damaged shared install:**
   - Reinstalls it in place, which repairs every worktree linked to it

5. **Link to an unshareable store install:**
   - Installs in the worktree and keeps it there (a local install)

6. **Missing links into the shared install:**
   - Lays them again; nothing is reinstalled

7. **Single link from an earlier release:**
   - Replaces it with a link per entry into the same install; nothing is
     reinstalled or written

`--fix` never touches Go `vendor/` unless vendor mode is active (see above),
so it cannot create the directory in a repository that gitignores it.

Example output:
```
Dependency Issues:
  ⚠ feature-x: local node_modules (720MB) instead of symlink
  ✗ feature-y: broken symlink → deps/xyz999/node_modules (missing)
  warn: main: stale symlink node_modules → old123/node_modules (lockfile changed to abc456); refreshed by the next install

Fix these issues? [y/N]: y
  ✓ feature-x: trashed local folder, created symlink → deps/abc123/node_modules
  ✓ feature-y: removed broken symlink, installed deps, created symlink → deps/abc123/node_modules
  ✓ main: removed stale symlink, created symlink → deps/abc456/vendor

Reclaimed: 720MB
Orphaned: old123/vendor (45MB) - run 'git hop env gc' to clean
```

## Common Scenarios

### Missing Lockfile

If a worktree has no lockfile (e.g., no `package-lock.json`), dependencies cannot be shared:

- git-hop will skip dependency sharing for that package manager
- Dependencies will be installed directly in the worktree (if you run the install command manually)
- A warning will be shown suggesting you commit a lockfile

### Hash Collisions

SHA256 first 6 characters provides ~16M combinations. Collisions are extremely unlikely but handled:

- If a collision is detected (same hash, different lockfile content)
- git-hop automatically uses the first 12 characters instead
- This provides ~68 billion combinations

### Manual Installation

If you install in a worktree yourself:

```bash
rm -rf node_modules   # removes the worktree's links only
npm install
```

This creates a real folder in the worktree, disconnecting it from shared storage:

- Other branches remain unaffected (still use shared version)
- `git hop doctor` detects this: "local node_modules ... instead of symlink"
- `git hop doctor --fix` links the worktree into shared storage again
- The local folder is moved to trash (recoverable if needed)

### Emptying a worktree's node_modules

A worktree's `node_modules` holds links into the shared install, so
emptying it removes only those links:

- `npm ci` removes every entry of `node_modules`, then installs a real
  `node_modules` in the worktree it ran in. The shared install and every
  other worktree are untouched. `git hop doctor` reports that worktree's
  install as a local folder, and `git hop doctor --fix` (or the next
  install git-hop runs there) moves it to the trash and links the
  worktree again.
- `rm -rf node_modules/*` removes the visible links. `git hop doctor`
  reports them missing
  (`node_modules is missing links into shared install abc123/node_modules`),
  and `git hop doctor --fix` lays them again without reinstalling.

A worktree still on a single link from an earlier release is the
exception: through it, `npm ci` or `rm -rf node_modules/*` empties the
install for every worktree. git-hop notices, since the install is then
missing entries it was made with: `git hop doctor` reports each worktree
linked to it (`shared install abc123/node_modules is missing entries`),
and the next install git-hop runs for that lockfile reinstalls it
(`git hop doctor --fix`, `git hop add`, or `git hop env start`). Convert
such links first (see [Single links from earlier releases](#single-links-from-earlier-releases)).

### npm and yarn in a worktree

Node, `npm run`, `npx`, `npm exec` and `npm rebuild` work through the
links. npm's own view of the tree does not:

- **`npm ls` exits 1**, reporting every package `invalid` and its
  dependencies `UNMET DEPENDENCY`. npm reads each link as a link to a
  directory outside the project, which the lockfile does not describe, and
  it discards its hidden lockfile (`.package-lock.json`) whenever a link
  leads out of the project, so no copy of it helps.
- **`npm install`**, `npm prune` and `npm install <package>` replace every
  link with a real package directory: the worktree ends up with its own
  install and stops sharing. The shared install is not written. `git hop
  doctor` reports the worktree's install as a local folder; `git hop
  doctor --fix`, or the next install git-hop runs there, links it again
  (the local folder goes to the trash). To change dependencies, change the
  lockfile and let git-hop install for the new lockfile.

yarn (1, and 2+ with `nodeLinker: node-modules`) finds its copied state
file up to date, so `yarn install` in a worktree leaves the links alone.

### Concurrent Access

Multiple branches can safely share the same dependency installation:

- Each branch gets its own links into the same shared storage
- No locking needed for reads
- Removing entries of one worktree's `node_modules` removes its links
  only; writing a file inside a linked package directory writes into the
  install every linked worktree uses
- Worktrees set up at the same time with the same lockfile wait for one
  install (see [Concurrent runs](#concurrent-runs))

## Best Practices

### 1. Commit Lockfiles

Always commit lockfiles to your repository:

```bash
git add package-lock.json go.sum requirements.txt
git commit -m "Add lockfiles for dependency sharing"
```

### 2. Run Doctor After Issues

If you experience dependency problems:

```bash
git hop doctor
git hop doctor --fix
```

### 3. Regular Garbage Collection

Clean up orphaned dependencies periodically:

```bash
# Check what can be cleaned
git hop env gc --dry-run

# Clean up when ready
git hop env gc
```

### 4. Understand Symlinks

Some tools may not work correctly with symlinked dependencies. If you encounter issues:

- Check if the tool supports symlinks
- If not, you may need to use local installations for that specific branch
- Report the issue to the tool maintainer

## Implementation Details

For developers interested in the implementation:

- **Package manager detection**: `internal/services/package_managers.go`
- **Dependency management**: `internal/services/deps_manager.go`, `internal/services/deps_link.go`
- **Per-entry links**: `internal/services/deps_entries.go` (layout), `internal/services/deps_entries_link.go` (link, relink, migration), `internal/services/deps_entries_audit.go` (doctor)
- **Registry tracking**: `internal/services/deps_registry.go`
- **Trash utility**: `internal/services/trash.go`
- **Command integration**: `cmd/env.go`, `cmd/env_gc.go`, `cmd/doctor.go`

The system uses:
- SHA256 hashing for lockfile fingerprints
- A link per install entry for zero-copy sharing
- JSON registry for usage tracking
- System trash for safe deletion (recoverable)
