//go:build unix

package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// signalHook replaces watchSignals for one test. After the real loop returns
// it closes returned, then blocks the goroutine until gate is closed. sigs is
// run's signal channel.
type signalHook struct {
	sigs     <-chan os.Signal
	returned chan struct{}
	gate     chan struct{}
}

func hookWatchSignals(t *testing.T) *signalHook {
	t.Helper()
	h := &signalHook{returned: make(chan struct{}), gate: make(chan struct{})}
	orig := watchSignals
	watchSignals = func(sigs <-chan os.Signal, quit <-chan struct{}, cancel context.CancelFunc, log *slog.Logger) {
		h.sigs = sigs
		orig(sigs, quit, cancel, log)
		close(h.returned)
		<-h.gate
	}
	t.Cleanup(func() { watchSignals = orig })
	return h
}

// TestRunStopsSignalWatcher proves that run stops signal delivery and waits
// for the signal goroutine before it returns, so nothing that can call
// os.Exit or hold signal.Notify outlives run. Not parallel: it swaps a hook.
func TestRunStopsSignalWatcher(t *testing.T) {
	be := okBackend(t, "a")
	hook := hookWatchSignals(t)
	r := startRun(t, writeConfig(t, baseConfig(be.URL)))
	// On failure, open the gate before startRun's cleanup waits for run.
	t.Cleanup(func() {
		select {
		case <-hook.gate:
		default:
			close(hook.gate)
		}
	})
	r.addr(t)
	r.cancel()

	// (a) run waits for the goroutine, which the hook holds open.
	select {
	case <-hook.returned:
	case <-time.After(waitTimeout):
		t.Fatal("the signal goroutine did not return after cancel")
	}
	select {
	case err := <-r.errc:
		r.errc <- err
		t.Fatalf("run returned (%v) while the signal goroutine was still running", err)
	case <-time.After(gateWindow):
	}
	close(hook.gate)
	if err := r.wait(t); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}

	// (b) run stopped signal delivery. mine is registered first, so the
	// self-signal cannot kill the test process.
	mine := make(chan os.Signal, 1)
	signal.Notify(mine, syscall.SIGTERM)
	defer signal.Stop(mine)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mine:
	case <-time.After(waitTimeout):
		t.Fatal("test SIGTERM was not delivered")
	}
	// Not a duplicate of the deferred Stop: it is the sync point. Stop takes the handlers lock that process() holds during delivery, so once it returns any send to run's channel has already happened; without it the check below could pass with signal.Stop(sigs) removed.
	signal.Stop(mine)
	if n := len(hook.sigs); n != 0 {
		t.Fatalf("run's signal channel received %d signal(s) after run returned", n)
	}
}
