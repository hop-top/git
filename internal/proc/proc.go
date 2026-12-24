// Package proc runs the commands git-hop waits for, so that the one running
// now can be named, told from another process that got its number later, and
// stopped.
package proc

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
)

// ID is a process: its number, and when it started, which together are its
// own.
type ID struct {
	PID     int
	Started string
	Name    string
}

var (
	mu      sync.Mutex
	current *os.Process
	watch   func(ID)
)

// Watch calls f with each command Run starts, until stop.
func Watch(f func(ID)) (stop func()) {
	mu.Lock()
	defer mu.Unlock()
	watch = f
	return func() {
		mu.Lock()
		defer mu.Unlock()
		watch = nil
	}
}

// Run is c.Run for a command git-hop waits for.
func Run(c *exec.Cmd) error {
	if err := c.Start(); err != nil {
		return err
	}
	mu.Lock()
	previous := current
	current = c.Process
	if watch != nil {
		started, _ := startTime(c.Process.Pid)
		watch(ID{PID: c.Process.Pid, Started: started, Name: filepath.Base(c.Path)})
	}
	mu.Unlock()
	defer func() {
		mu.Lock()
		current = previous
		mu.Unlock()
	}()
	return c.Wait()
}

// Stop asks the command running now, if any, to end.
func Stop() {
	mu.Lock()
	defer mu.Unlock()
	if current != nil {
		_ = current.Signal(syscall.SIGTERM)
	}
}

// Alive reports whether id is still running. Where the system does not say
// when a process started, nothing is.
func Alive(id ID) bool {
	if id.PID <= 0 || id.Started == "" {
		return false
	}
	started, ok := startTime(id.PID)
	return ok && started == id.Started
}
