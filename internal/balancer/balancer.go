// Package balancer holds the pluggable strategies that choose a backend for
// each request or connection (ARCHITECTURE.md §3). Strategies pick from the
// candidates they are given; filtering out unhealthy backends is the pool's job.
package balancer

import (
	"sync/atomic"

	"github.com/mikefodor/LoadBalancer/internal/backend"
)

// Balancer chooses a backend. It takes no *http.Request, so the same
// strategies can serve TCP routing later.
type Balancer interface {
	// Pick returns one element of candidates, and a done func the caller must call
	// exactly once when the work sent to that backend has finished (success, error
	// or panic). candidates is never empty. Implementations must be safe for
	// concurrent use.
	Pick(candidates []*backend.Backend) (b *backend.Backend, done func())
}

// RoundRobin rotates through the candidates with one lock-free atomic counter
// (§6). The zero value is ready to use. Because it indexes into whatever slice
// it is given, the rotation shifts slightly when the healthy set changes
// (§3 trade-off A).
type RoundRobin struct{ n atomic.Uint64 }

var _ Balancer = (*RoundRobin)(nil)

// noop is shared so that a pick does not allocate a closure.
func noop() {}

// Pick returns candidates[(n.Add(1)-1) % len(candidates)] and a no-op done.
// It panics if candidates is empty, which the Balancer contract rules out.
func (r *RoundRobin) Pick(candidates []*backend.Backend) (*backend.Backend, func()) {
	i := (r.n.Add(1) - 1) % uint64(len(candidates))
	return candidates[i], noop
}
