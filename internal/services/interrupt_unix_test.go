//go:build !windows

package services_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// A second signal ends the process while fn is still cleaning up; the first
// one coming twice, as it does through git, does not. This test is run again
// as the process to signal.
func TestInterruptible_SecondSignal(t *testing.T) {
	if os.Getenv("INTERRUPTIBLE_CHILD") != "" {
		services.Interruptible(func(ctx context.Context) {
			fmt.Println("ready")
			<-ctx.Done()
			fmt.Println("cleaning")
			_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			fmt.Println("cleaned")
		})
		os.Exit(7)
	}
	run := func(second func(kill func(), finish func())) (code int, last string) {
		c := exec.Command(os.Args[0], "-test.run=^TestInterruptible_SecondSignal$")
		c.Env = append(os.Environ(), "INTERRUPTIBLE_CHILD=1")
		in, err := c.StdinPipe()
		assert.NoError(t, err)
		out, err := c.StdoutPipe()
		assert.NoError(t, err)
		assert.NoError(t, c.Start())
		defer func() { _ = c.Process.Kill() }()
		kill := func() { assert.NoError(t, c.Process.Signal(syscall.SIGINT)) }
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			last = lines.Text()
			switch last {
			case "ready":
				kill()
			case "cleaning":
				second(kill, func() { _, _ = in.Write([]byte("\n")) })
			}
		}
		var exit *exec.ExitError
		assert.True(t, errors.As(c.Wait(), &exit))
		return exit.ExitCode(), last
	}

	code, last := run(func(kill, _ func()) {
		time.Sleep(services.RepeatedSignal + 200*time.Millisecond)
		kill()
	})
	assert.Equal(t, 130, code)
	assert.Equal(t, "cleaning", last)

	code, last = run(func(kill, finish func()) { kill(); finish() })
	assert.Equal(t, 7, code)
	assert.Equal(t, "cleaned", last)
}
