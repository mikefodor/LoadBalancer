package testutil

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTB records Fatalf and stops the calling goroutine like the real one.
type fakeTB struct {
	testing.TB
	failed atomic.Bool
}

func (f *fakeTB) Helper() {}
func (f *fakeTB) Fatalf(string, ...any) {
	f.failed.Store(true)
	runtime.Goexit()
}

func TestWaitForSucceeds(t *testing.T) {
	var n atomic.Int32
	WaitFor(t, func() bool { return n.Add(1) >= 3 }, 5*time.Second)
	if n.Load() < 3 {
		t.Fatalf("cond called %d times, want >= 3", n.Load())
	}
}

func TestWaitForTimesOut(t *testing.T) {
	f := &fakeTB{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		WaitFor(f, func() bool { return false }, 30*time.Millisecond)
		t.Error("WaitFor returned after timeout; want Fatalf")
	}()
	<-done
	if !f.failed.Load() {
		t.Fatal("WaitFor did not call Fatalf on timeout")
	}
}
