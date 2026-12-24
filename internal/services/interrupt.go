package services

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// Interruptible runs fn with a context that SIGINT, SIGTERM or SIGHUP
// cancels, so fn can clean up before the process ends. It returns the signal that
// arrived, nil if none; the caller ends the process for it.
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
			cancel()
			got <- s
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
