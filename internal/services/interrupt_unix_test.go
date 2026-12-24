//go:build !windows

package services_test

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/services"
)

func TestInterruptible_CancelsAndReportsTheSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		cancelled := false
		got := services.Interruptible(func(ctx context.Context) {
			assert.NoError(t, syscall.Kill(os.Getpid(), sig))
			select {
			case <-ctx.Done():
				cancelled = true
			case <-time.After(5 * time.Second):
			}
		})
		assert.True(t, cancelled, "%s", sig)
		assert.Equal(t, sig, got)
	}
	assert.Nil(t, services.Interruptible(func(context.Context) {}))
}
