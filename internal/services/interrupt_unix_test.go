//go:build !windows

package services_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"hop.top/git/internal/services"
)

func TestInterruptible_CancelsAndReportsTheSignal(t *testing.T) {
	// Interruptible leaves an ignored signal ignored (see the test below),
	// and a test run can inherit that (SIGHUP under nohup, SIGINT in a
	// background job): handle them again for this test.
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if signal.Ignored(sig) {
			signal.Notify(make(chan os.Signal, 1), sig)
			t.Cleanup(func() { signal.Ignore(sig) })
		}
	}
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

// A signal the caller ignores, as nohup does, stays ignored: it neither
// cancels fn nor ends the process. This test is run again as the process
// that ignores them.
func TestInterruptible_IgnoredSignalStaysIgnored(t *testing.T) {
	if os.Getenv("INTERRUPTIBLE_IGNORING") != "" {
		signal.Ignore(os.Interrupt, syscall.SIGHUP)
		got := services.Interruptible(func(context.Context) {
			for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP} {
				if !signal.Ignored(sig) {
					os.Exit(7)
				}
				_ = syscall.Kill(os.Getpid(), sig)
			}
		})
		if got != nil {
			os.Exit(8)
		}
		os.Exit(0)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestInterruptible_IgnoredSignalStaysIgnored$")
	c.Env = append(os.Environ(), "INTERRUPTIBLE_IGNORING=1")
	out, err := c.CombinedOutput()
	assert.NoError(t, err, "%s", out)
}

// A second signal ends the process while fn is still cleaning up; the first
// one coming twice, as it does through git, does not. This test is run again
// as the process to signal: its fn cleans up until a while after the second
// signal has come.
func TestInterruptible_SecondSignal(t *testing.T) {
	if os.Getenv("INTERRUPTIBLE_CHILD") != "" {
		seen := make(chan os.Signal, 2)
		signal.Notify(seen, os.Interrupt)
		services.Interruptible(func(ctx context.Context) {
			fmt.Println("ready")
			<-ctx.Done()
			<-seen
			fmt.Println("cleaning")
			<-seen
			time.Sleep(200 * time.Millisecond)
		})
		os.Exit(7)
	}
	for _, tc := range []struct {
		name string
		wait time.Duration
		want int
	}{
		{"the same one again", 0, 7},
		{"a second one", services.RepeatedSignal + 200*time.Millisecond, 130},
	} {
		c := exec.Command(os.Args[0], "-test.run=^TestInterruptible_SecondSignal$")
		c.Env = append(os.Environ(), "INTERRUPTIBLE_CHILD=1")
		out, err := c.StdoutPipe()
		assert.NoError(t, err)
		assert.NoError(t, c.Start())
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if lines.Text() == "cleaning" {
				time.Sleep(tc.wait)
			}
			assert.NoError(t, c.Process.Signal(os.Interrupt))
		}
		var exit *exec.ExitError
		if assert.True(t, errors.As(c.Wait(), &exit), tc.name) {
			assert.Equal(t, tc.want, exit.ExitCode(), tc.name)
		}
	}
}
