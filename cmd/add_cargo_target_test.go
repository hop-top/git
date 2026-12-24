package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/config"
	"hop.top/git/internal/hop"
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
