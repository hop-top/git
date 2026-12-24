//go:build linux || darwin

package proc

import (
	"os/exec"
	"testing"
	"time"
)

func TestRun_NamesTheCommandAndStopsIt(t *testing.T) {
	started := make(chan ID, 1)
	stop := Watch(func(id ID) { started <- id })
	done := make(chan error, 1)
	go func() { done <- Run(exec.Command("sleep", "60")) }()
	id := <-started
	stop()
	if id.Name != "sleep" || !Alive(id) {
		t.Errorf("%+v: alive = %v", id, Alive(id))
	}
	if other := (ID{PID: id.PID, Started: "0"}); Alive(other) {
		t.Error("another process with the number counts")
	}
	for ended := false; !ended; {
		Stop()
		select {
		case err := <-done:
			if err == nil {
				t.Error("the command was not stopped")
			}
			ended = true
		case <-time.After(10 * time.Millisecond):
		}
	}
	if Alive(id) {
		t.Error("it counts as alive once it ended")
	}
	Stop() // nothing runs
	if err := Run(exec.Command("true")); err != nil {
		t.Error(err)
	}
}

// One that ended and was not waited for is not alive.
func TestAlive_Zombie(t *testing.T) {
	c := exec.Command("sh", "-c", "read x")
	in, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	at, ok := startTime(c.Process.Pid)
	if !ok {
		t.Fatal("no start time")
	}
	_ = in.Close()
	id := ID{PID: c.Process.Pid, Started: at}
	for end := time.Now().Add(10 * time.Second); Alive(id); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a zombie counts as alive")
		}
	}
	_ = c.Wait()
}
