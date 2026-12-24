package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/services"
)

func TestReportCargoTarget(t *testing.T) {
	out := captureStdout(t, func() {
		for _, r := range []services.CargoProjectResult{
			{CargoTargetResult: services.CargoTargetResult{Source: "/hub/main"}},
			{Project: "rs", CargoTargetResult: services.CargoTargetResult{Source: "/hub/main", Rebuild: []string{"a-1", "b-2"}}},
			{Project: "sdk/rs", CargoTargetResult: services.CargoTargetResult{Skipped: "a build is running there"}},
		} {
			reportCargoTarget(r)
		}
	})

	assert.Equal(t, `Cloned target/ from /hub/main (copy-on-write)
Cloned rs/target/ from /hub/main (copy-on-write)
Left out of it, to build again here, what recorded paths of that worktree: a, b
Did not clone sdk/rs/target/: a build is running there
`, out)
	_, stderr := captureStreams(t, func() {
		reportCargoTarget(services.CargoProjectResult{Project: "rs", Err: errors.New("disk full")})
	})
	assert.Contains(t, stderr, "could not clone rs/target/: disk full")
}
