package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// cargoSettings are the files, looked for in a directory and each above
// it, that choose the toolchain Cargo runs and how it builds.
var cargoSettings = []string{
	filepath.Join(".cargo", "config"),
	filepath.Join(".cargo", "config.toml"),
	"rust-toolchain",
	"rust-toolchain.toml",
}

// cargoDirEnv are the environment variables that move Cargo's build output
// out of the worktree's target/.
var cargoDirEnv = []string{"CARGO_TARGET_DIR", "CARGO_BUILD_TARGET_DIR", "CARGO_BUILD_BUILD_DIR"}

// cargoFingerprint is the name and content of every settings file that
// applies to a build in dir, nearest first. Worktrees with equal
// fingerprints are built with the same toolchain file and Cargo config.
func cargoFingerprint(dir string) ([]string, error) {
	var found []string
	for {
		for _, name := range cargoSettings {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			found = append(found, name+"\x00"+string(data))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return found, nil
		}
		dir = parent
	}
}

func sameCargoSettings(a, b string) (bool, error) {
	fa, err := cargoFingerprint(a)
	if err != nil {
		return false, err
	}
	fb, err := cargoFingerprint(b)
	if err != nil {
		return false, err
	}
	return slices.Equal(fa, fb), nil
}

// cargoMovesTarget says why a build in worktree would not use
// worktree/target, or "" when it would: an environment variable, or a
// Cargo config (the worktree's, one above it, or Cargo home's) setting
// build.target-dir or build.build-dir. Any value counts.
func cargoMovesTarget(worktree string, getenv func(string) string) string {
	for _, name := range cargoDirEnv {
		if getenv(name) != "" {
			return name + " is set"
		}
	}

	var files []string
	for dir := worktree; ; dir = filepath.Dir(dir) {
		files = append(files, filepath.Join(dir, ".cargo", "config"), filepath.Join(dir, ".cargo", "config.toml"))
		if filepath.Dir(dir) == dir {
			break
		}
	}
	home := getenv("CARGO_HOME")
	if home == "" {
		if user, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(user, ".cargo")
		}
	}
	if home != "" {
		files = append(files, filepath.Join(home, "config"), filepath.Join(home, "config.toml"))
	}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "cannot read " + file
		}
		var cfg struct {
			Include any `toml:"include"`
			Build   struct {
				TargetDir string `toml:"target-dir"`
				BuildDir  string `toml:"build-dir"`
			} `toml:"build"`
		}
		if err := toml.Unmarshal(data, &cfg); err != nil {
			first, _, _ := strings.Cut(err.Error(), "\n")
			return fmt.Sprintf("cannot parse %s: %s", file, first)
		}
		if cfg.Include != nil {
			// What it includes could move target/ or differ between the
			// worktrees, and is not followed.
			return file + " uses include"
		}
		if cfg.Build.TargetDir != "" || cfg.Build.BuildDir != "" {
			return file + " sets build.target-dir or build.build-dir"
		}
	}
	return ""
}
