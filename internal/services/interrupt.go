package services

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// repeatedSignal is how soon after the first a signal is taken for the same
// one: on Ctrl-C the terminal signals git-hop, and git, which runs it,
// passes its own on.
const repeatedSignal = 300 * time.Millisecond

// SignalExitCode is the exit status of a process that ends for s: 128 and
// its number, as a shell reports one that s killed.
func SignalExitCode(s os.Signal) int {
	if s, ok := s.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

// Interruptible runs fn with a context that SIGINT, SIGTERM or SIGHUP
// cancels, so fn can clean up before the process ends. It returns the signal that
// arrived, nil if none; the caller ends the process for it. A second signal
// ends the process at once, whatever fn is doing.
func Interruptible(fn func(ctx context.Context)) os.Signal {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	watched := []os.Signal{syscall.SIGTERM}
	// One ignored by the caller (nohup) stays ignored.
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			watched = append(watched, s)
		}
	}
	signal.Notify(signals, watched...)
	defer signal.Stop(signals)

	done := make(chan struct{})
	got := make(chan os.Signal, 1)
	go func() {
		select {
		case s := <-signals:
			first := time.Now()
			cancel()
			got <- s
			for {
				select {
				case s := <-signals:
					if time.Since(first) > repeatedSignal {
						os.Exit(SignalExitCode(s))
					}
				case <-done:
					return
				}
			}
		case <-done:
			got <- nil
		}
	}()
	fn(ctx)
	close(done)
	if s := <-got; s != nil {
		return s
	}
	// One that arrived as fn returned.
	select {
	case s := <-signals:
		return s
	default:
		return nil
	}
}
