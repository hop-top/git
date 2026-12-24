package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
	"hop.top/git/internal/services"
)

// hop.json marks the worktrees ForkAttach added; their build output is
// never cloned.
func TestForkWorktrees(t *testing.T) {
	org := "someone"
	hub := &hop.Hub{Path: "/hub", Config: &config.HubConfig{Branches: map[string]config.HubBranch{
		"main":              {Path: "/hub/hops/main"},
		"main-fork-someone": {Path: "hops/main-fork-someone", Fork: &org},
	}}}

	assert.Equal(t, []string{"/hub/hops/main-fork-someone"}, forkWorktrees(hub))
}

func TestCargoTargetLines(t *testing.T) {
	const cloned = "Cloned target/ from /hub/main (copy-on-write)"
	const leftOut = "Left out of it, to build again here, what recorded paths of that worktree: "
	for name, tc := range map[string]struct {
		res  services.CargoTargetResult
		want []string
	}{
		"nothing to say": {},
		"skipped": {
			res:  services.CargoTargetResult{Skipped: "no Cargo.lock to match"},
			want: []string{"Did not clone target/: no Cargo.lock to match"},
		},
		"cloned whole": {
			res:  services.CargoTargetResult{Source: "/hub/main"},
			want: []string{cloned},
		},
		"each package once, without its hash": {
			res: services.CargoTargetResult{Source: "/hub/main", Rebuild: []string{
				"libz-sys-0123456789abcdef", "libz-sys-fedcba9876543210", "ring-0123456789abcdef",
			}},
			want: []string{cloned, leftOut + "libz-sys, ring"},
		},
		"five named": {
			res:  services.CargoTargetResult{Source: "/hub/main", Rebuild: []string{"a-1", "b-1", "c-1", "d-1", "e-1", "e-2"}},
			want: []string{cloned, leftOut + "a, b, c, d, e"},
		},
		"the rest counted by package": {
			res:  services.CargoTargetResult{Source: "/hub/main", Rebuild: []string{"a-1", "b-1", "c-1", "d-1", "e-1", "f-1", "f-2", "g-1"}},
			want: []string{cloned, leftOut + "a, b, c, d, e and 2 more"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, cargoTargetLines("", tc.res))
		})
	}
}

// A project below the root is named by its folder.
func TestCargoTargetLines_Nested(t *testing.T) {
	assert.Equal(t, []string{"Cloned sdk/rs/target/ from /hub/main (copy-on-write)"},
		cargoTargetLines("sdk/rs", services.CargoTargetResult{Source: "/hub/main"}))
	assert.Equal(t, []string{"Did not clone rs/target/: a build is running there"},
		cargoTargetLines("rs", services.CargoTargetResult{Skipped: "a build is running there"}))
}
