package services_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/services"
)

// A source whose build locks cannot be checked is refused: a build there
// could not be seen.
func TestCargoTarget_FilesystemWithoutLocksRefuses(t *testing.T) {
	h := newCargoHub(t)
	src := built(t, rustWorktree(t, h.dir, "src", "v1"), h.hourAgo)
	dest := rustWorktree(t, h.dir, "feat", "v1")
	t.Cleanup(services.SetBorrowForTest(func(string) (func(), bool, error) {
		return nil, false, fmt.Errorf("%w: flock", errors.ErrUnsupported)
	}))

	res := cloneTarget(t, h.request(dest, src, src))

	assert.Empty(t, res.Source)
	assert.Contains(t, res.Skipped, "its build locks cannot be checked")
	assertNoTarget(t, dest)
}
