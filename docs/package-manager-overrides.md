# Package Manager Install Command Overrides

Git Hop allows you to customize package manager install commands at multiple levels with a clear hierarchy:

1. **Branch-level** (highest priority) - per worktree customization
2. **Repository-level** - shared across all branches in a repo
3. **Global-level** (fallback) - default behavior for all repos

## Configuration Hierarchy

### 1. Global Configuration

Define default package managers in `~/.config/git-hop/managers.json`:

```json
{
  "packageManagers": [
    {
      "name": "npm",
      "detectFiles": ["package.json"],
      "lockFiles": ["package-lock.json"],
      "depsDir": "node_modules",
      "installCmd": ["npm", "ci"]
    },
    {
      "name": "pnpm",
      "detectFiles": ["pnpm-lock.yaml"],
      "lockFiles": ["pnpm-lock.yaml"],
      "depsDir": "node_modules",
      "installCmd": ["pnpm", "install", "--frozen-lockfile"]
    }
  ]
}
```

### 2. Repository-Level Overrides

Override install commands for all branches in a repository in the hopspace `hop.json` (the hub's own `hop.json`; `$GIT_HOP_DATA_HOME/<org>/<repo>/hop.json` for a hub cloned with `--global`):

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
    }
  }
}
```

This overrides the global npm config for **all branches** in this repository.

### 3. Branch-Level Overrides

Override install commands for specific branches/worktrees in the same `hop.json`:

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
- `main` branch uses: `npm install --legacy-peer-deps` (repo-level override)
- `feature-experimental` branch uses: `npm install --force` (branch-level override)
- Any other branch would use: `npm install --legacy-peer-deps` (repo-level)
- If repo-level wasn't set, would use: `npm ci` (global default)

## Use Cases

### Use Case 1: Legacy Peer Dependencies

Some projects need `--legacy-peer-deps` for all branches:

```json
{
  "packageManagers": {
    "npm": {
      "installCmd": ["npm", "install", "--legacy-peer-deps"]
    }
  }
}
```

### Use Case 2: Experimental Branch with Different Flags

Testing a migration to a newer package manager behavior:

```json
{
  "branches": {
    "migration-npm-9": {
      "exists": true,
      "path": "/path/to/migration-npm-9",
      "packageManagers": {
        "npm": {
          "installCmd": ["npm", "install", "--strict-peer-deps"]
        }
      }
    }
  }
}
```

### Use Case 3: Development vs Production Builds

Development branches with dev dependencies:

```json
{
  "packageManagers": {
    "npm": {
      "installCmd": ["npm", "ci"]
    }
  },
  "branches": {
    "production": {
      "exists": true,
      "path": "/path/to/production",
      "packageManagers": {
        "npm": {
          "installCmd": ["npm", "ci", "--production"]
        }
      }
    }
  }
}
```

### Use Case 4: Custom Package Manager (Bun)

Add a custom package manager globally and override per repo:

**Global** (`~/.config/git-hop/managers.json`):
```json
{
  "packageManagers": [
    {
      "name": "bun",
      "detectFiles": ["bun.lockb"],
      "lockFiles": ["bun.lockb"],
      "depsDir": "node_modules",
      "installCmd": ["bun", "install", "--frozen-lockfile"]
    }
  ]
}
```

**Repository** (`hop.json`):
```json
{
  "packageManagers": {
    "bun": {
      "installCmd": ["bun", "install", "--no-cache"]
    }
  }
}
```

### Use Case 5: Python Virtual Environments

Different Python projects might need different flags. The command runs with
the worktree's own virtual environment (`depsDir`) activated, so `pip` is
that environment's:

**Global**:
```json
{
  "packageManagers": [
    {
      "name": "pip",
      "detectFiles": ["requirements.txt"],
      "lockFiles": ["requirements.txt"],
      "depsDir": "venv",
      "installCmd": ["pip", "install", "-r", "requirements.txt"]
    }
  ]
}
```

**Branch with extras**:
```json
{
  "branches": {
    "ml-experiment": {
      "exists": true,
      "path": "/path/to/ml-experiment",
      "packageManagers": {
        "pip": {
          "installCmd": ["sh", "-c", "pip install -r requirements.txt -r requirements-ml.txt"]
        }
      }
    }
  }
}
```

## How It Works

1. When you run `git hop add <branch>`, Git Hop:
   - Detects package managers in the worktree
   - Resolves the install command using the hierarchy
   - Runs the resolved command to install dependencies
   - Creates symlinks to shared dependency storage

2. The resolution happens in this order:
   ```
   Branch Override → Repo Override → Global Config
   ```

3. Only the `installCmd` can be overridden at repo/branch level. Other properties (detectFiles, lockFiles, depsDir) are inherited from the global package manager definition.

## Python Installs and `UV_PYTHON`

An install command for pip or uv, override scripts included, runs with the
worktree's own virtual environment (`depsDir`) activated, and without the
settings that would send it
[elsewhere](dependency-sharing.md#python-virtual-environments).

`UV_PYTHON` names the Python `uv sync` and `uv venv` make an environment with,
but for `uv pip` it is the
[environment installed into](https://docs.astral.sh/uv/reference/environment/#uv_python),
ahead of `VIRTUAL_ENV`. So the install command never sees your value. For the
built-in uv:

1. A missing environment is made with `uv venv`, using your `UV_PYTHON` if
   set, else following `.python-version` and `requires-python`. Without it,
   `uv pip` installs into a `.venv` of a parent directory.
2. With `UV_PYTHON` set and a `pyproject.toml` present, git-hop first runs
   `uv sync --frozen --dry-run --only-dev`, which creates and installs
   nothing. If uv would replace the environment for your Python, as a plain
   `uv sync` does, git-hop moves it aside, step 1 makes a new one, and the old
   one is deleted, or put back if uv fails.
3. The command runs with the environment's own interpreter as `UV_PYTHON`,
   which `uv pip` installs into and `uv sync` keeps, whatever
   `.python-version` says.

A pip install runs without `UV_PYTHON`.

If that check fails, the install stops with uv's message and your command does
not run: for example, when `requires-python` rules your Python out, or uv
cannot find it. A new worktree is then left without an environment, even if
your command would not have minded that Python. Change or unset `UV_PYTHON`
and run `git hop doctor --fix`.

### Writing overrides

- **The environment already exists** when the command starts. Current uv
  refuses a `uv venv` over it: write `uv venv --allow-existing`.
- **Removing it** with `UV_PYTHON` set removes the interpreter `UV_PYTHON`
  names, and the next uv call fails. Give the `uv venv` that follows a
  `--python`.

### Limits

git-hop does not read the command or uv's configuration, so these can still
install elsewhere:

- with `UV_PYTHON` unset, a script that removes `.venv` and then runs
  `uv pip install`: uv takes the `.venv` of a parent directory;
- a command that changes to a project outside the worktree and runs `uv sync`
  there, which writes to that project's environment;
- `--python`, `--system`, `--target`, `--prefix` or an assignment such as
  `UV_PYTHON=...` written in the command;
- `[pip]` settings (`system`, `python`, `target`, `prefix`) in a `uv.toml`, in
  `[tool.uv]` of `pyproject.toml`, or in the file `UV_CONFIG_FILE` names.

A [user-defined manager](dependency-sharing.md#python-virtual-environments)
named `uv` replaces the built-in one and runs without `UV_PYTHON`. git-hop does
not make its environment, check or replace it: where `.venv` is missing, its
`uv pip install` goes into the `.venv` of a parent directory.

## Built-in Package Managers

Git Hop includes these built-in package managers:

| Name | Detect Files | Lock Files | Deps Dir | Install Command |
|------|--------------|------------|----------|-----------------|
| npm | package.json | package-lock.json | node_modules | `npm ci` |
| pnpm | pnpm-lock.yaml | pnpm-lock.yaml | node_modules | `pnpm install --frozen-lockfile` |
| yarn | yarn.lock | yarn.lock | node_modules | `yarn install --frozen-lockfile` |
| go | go.mod | go.sum | vendor | `go mod download && go mod vendor` |
| pip | requirements.txt | requirements.txt | venv | `pip install -r requirements.txt` |
| uv | uv.lock | uv.lock | .venv | `uv sync --frozen` |
| cargo | Cargo.toml | Cargo.lock | target | `cargo fetch` |
| composer | composer.json | composer.lock | vendor | `composer install --no-dev` |
| bundler | Gemfile | Gemfile.lock | vendor/bundle | `bundle install --deployment` |

## Commands Affected

Package manager overrides affect these commands:

- `git hop add <branch>` - Uses resolved install command during worktree creation
- `git hop env start` - Uses resolved install command when ensuring dependencies
- `git hop deps fix` - Uses resolved install command when fixing dependency issues
- `git hop deps audit` - Reports using resolved configuration

## Tips

1. **Start with global config** - Define common package managers globally
2. **Override at repo level** - When all branches need the same special handling
3. **Override at branch level** - Only when specific branches need different behavior
4. **Use shell commands** - For complex installations, wrap in shell:
   ```json
   {
     "installCmd": ["sh", "-c", "npm ci && npm run postinstall"]
   }
   ```
5. **Validate commands exist** - Git Hop validates that the first command in `installCmd` exists in PATH

## Troubleshooting

### Override not working?

1. Check the hop.json syntax is valid JSON
2. Ensure package manager name matches exactly (case-sensitive)
3. Verify the command exists in PATH
4. Check precedence - branch overrides repo, repo overrides global

### Where is hop.json located?

The hopspace configuration is the hub's own `hop.json`. For a hub cloned
with `--global` (its `hop.json` has `"repo": {"mode": "global"}`) it is:
```
$GIT_HOP_DATA_HOME/<org>/<repo>/hop.json
```

Default `$GIT_HOP_DATA_HOME` is `~/.local/share/git-hop/`

### How to see what command will be used?

Currently, Git Hop silently resolves the command. A future version may add:
```bash
git hop deps show-config <branch>
```

## API Reference

### PackageManagerOverride Structure

```go
type PackageManagerOverride struct {
    InstallCmd []string `json:"installCmd,omitempty"`
}
```

### Configuration Locations

```
~/.config/git-hop/managers.json        # Global package / environment managers
<hub>/hop.json                             # Hopspace config (default clone)
$GIT_HOP_DATA_HOME/<org>/<repo>/hop.json   # Hopspace config (--global clone)
```

### Example Full Configuration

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
      "path": "/Users/user/.local/share/git-hop/myorg/myrepo/main",
      "lastSync": "2024-01-15T10:30:00Z"
    },
    "feature-x": {
      "exists": true,
      "path": "/Users/user/.local/share/git-hop/myorg/myrepo/feature-x",
      "lastSync": "2024-01-15T10:35:00Z",
      "packageManagers": {
        "npm": {
          "installCmd": ["npm", "install", "--force"]
        }
      }
    }
  }
}
```
