// Package testutil holds helpers shared by tests in this repository.
package testutil

import (
	"testing"
	"time"
)

// pollInterval is how often WaitFor re-checks its condition.
const pollInterval = 5 * time.Millisecond

// WaitFor polls cond until it returns true or timeout elapses, in which case
// it fails the test with t.Fatalf. It uses a ticker and a timer instead of
// time.Sleep so a test waits only as long as the state needs.
func WaitFor(t testing.TB, cond func() bool, timeout time.Duration) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			// One last check so a condition that became true just as the
			// timer fired is not reported as a failure.
			if cond() {
				return
			}
			t.Fatalf("condition not met within %s", timeout)
			return
		}
	}
}
