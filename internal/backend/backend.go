// Package backend holds the upstream servers and their health flags
// (ARCHITECTURE.md §3). The pool is fixed at construction; only each
// backend's health flag changes at runtime.
package backend

import (
	"net/url"
	"sync/atomic"
)

// Backend is one upstream server.
type Backend struct {
	URL *url.URL

	// healthy is written by Checker.Init before serving starts, then only by
	// this backend's health goroutine; request goroutines read it (§6). Its
	// zero value is false, so a new backend starts unhealthy until a probe
	// passes.
	healthy atomic.Bool
}

// New returns an unhealthy backend for u.
func New(u *url.URL) *Backend {
	return &Backend{URL: u}
}

// Healthy reports whether the backend is currently in rotation.
func (b *Backend) Healthy() bool { return b.healthy.Load() }

// SetHealthy sets the health flag. Only the health checker calls it.
func (b *Backend) SetHealthy(v bool) { b.healthy.Store(v) }

// Pool is immutable after construction (no config reload in v1).
type Pool struct{ all []*Backend }

// NewPool returns a pool of bs. It copies bs, so later changes to the
// caller's slice do not affect the pool.
func NewPool(bs ...*Backend) *Pool {
	return &Pool{all: append([]*Backend(nil), bs...)}
}

// Healthy returns a fresh slice of the healthy backends, in pool order. It is
// empty, never nil, when none is healthy. Callers may modify the result.
func (p *Pool) Healthy() []*Backend {
	out := make([]*Backend, 0, len(p.all))
	for _, b := range p.all {
		if b.Healthy() {
			out = append(out, b)
		}
	}
	return out
}

// All returns a copy of every backend, healthy or not, in pool order.
func (p *Pool) All() []*Backend {
	return append([]*Backend(nil), p.all...)
}
