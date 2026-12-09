// Package health is the active health checker (ARCHITECTURE.md §6). Init runs
// one startup probe round that sets each backend's initial state; Run then
// probes every backend on a ticker and flips its health flag after rise
// consecutive passes or fall consecutive failures.
package health

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/backend"
)

// maxDrain bounds how much of a probe response body is read before closing it,
// so a backend that streams a huge or endless body cannot stall a probe.
const maxDrain = 64 << 10

// Options configures a Checker. The caller passes values that already passed
// config validation; see New.
type Options struct {
	// Path is joined to each backend URL with url.URL.JoinPath.
	Path string
	// Interval is the time between probes of one backend in Run.
	Interval time.Duration
	// Timeout bounds every single probe, in Init and in Run.
	Timeout time.Duration
	// Rise is the number of consecutive passes that make an unhealthy backend
	// healthy; Fall the number of consecutive failures that make a healthy
	// backend unhealthy.
	Rise, Fall int
	// Logger receives transition and probe logs. Nil means slog.Default().
	Logger *slog.Logger
}

// Checker probes the backends of one pool. Its only shared mutable state is
// each Backend's health flag; the pass and fail counters live inside the
// per-backend goroutines started by Run.
type Checker struct {
	pool   *backend.Pool
	opts   Options
	log    *slog.Logger
	client *http.Client

	// probe checks one backend and returns nil on a pass. It defaults to
	// httpProbe; tests replace it to drive the state machine. probeOnce applies
	// the per-probe timeout to ctx before calling it.
	probe func(ctx context.Context, b *backend.Backend) error
}

// New returns a Checker for pool. It trusts opts: config validation already
// guarantees Rise and Fall >= 1, positive durations and Timeout < Interval, so
// New does not check them again. A nil opts.Logger falls back to
// slog.Default().
func New(pool *backend.Pool, opts Options) *Checker {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	c := &Checker{pool: pool, opts: opts, log: log, client: newClient()}
	c.probe = c.httpProbe
	return c
}

// newClient returns the probe-only HTTP client. It is separate from the proxy
// transport so a probe never queues behind user traffic, never uses an
// environment proxy, and opens a fresh connection every time: a reused
// connection could pass while the backend no longer accepts new ones.
func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{}).DialContext,
		},
		// A redirect may point at another host and says nothing about this
		// backend, so the 3xx itself is the (failing) answer.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		// No Client.Timeout: probeOnce sets the deadline on the context.
	}
}

// probeOnce runs one probe bounded by opts.Timeout. Applying the timeout here,
// rather than inside httpProbe, bounds fake probes in tests the same way.
func (c *Checker) probeOnce(ctx context.Context, b *backend.Backend) error {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	return c.probe(ctx, b)
}

// Init probes every backend once, in parallel, and returns when all probes
// have finished, so it takes at most one probe timeout. A pass sets the
// backend healthy (skipping rise for this first round), a fail sets it
// unhealthy. If no backend passes, it logs a warning.
func (c *Checker) Init(ctx context.Context) {
	bs := c.pool.All()
	var (
		wg     sync.WaitGroup
		passed atomic.Int64
	)
	for _, b := range bs {
		wg.Go(func() {
			err := c.probeOnce(ctx, b)
			b.SetHealthy(err == nil)
			if err != nil {
				c.log.Warn("startup probe failed; backend starts unhealthy",
					"backend", b.URL.Redacted(), "error", err)
				return
			}
			passed.Add(1)
			c.log.Info("startup probe passed; backend starts healthy",
				"backend", b.URL.Redacted())
		})
	}
	wg.Wait()
	if len(bs) > 0 && passed.Load() == 0 {
		c.log.Warn("no backend passed the startup probe; requests get 503 until one does",
			"backends", len(bs))
	}
}

// Run starts one probe goroutine per backend and blocks until ctx is canceled
// and every one of them has exited.
func (c *Checker) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, b := range c.pool.All() {
		wg.Go(func() { c.watch(ctx, b) })
	}
	wg.Wait()
}

// watch is one backend's probe loop. passes and fails are local to it, so
// they need no synchronization.
func (c *Checker) watch(ctx context.Context, b *backend.Backend) {
	t := time.NewTicker(c.opts.Interval)
	defer t.Stop()

	var passes, fails int
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		err := c.probeOnce(ctx, b)
		if ctx.Err() != nil {
			// Shutting down: a probe cut short by cancel says nothing about
			// the backend, so don't count it or log a false transition.
			return
		}

		if err == nil {
			fails = 0
			if b.Healthy() {
				continue
			}
			passes++
			if passes >= c.opts.Rise {
				b.SetHealthy(true)
				c.log.Warn("backend is healthy",
					"backend", b.URL.Redacted(), "consecutive_passes", passes)
				passes = 0
			}
			continue
		}

		passes = 0
		if !b.Healthy() {
			c.log.Debug("backend still unhealthy",
				"backend", b.URL.Redacted(), "error", err)
			continue
		}
		fails++
		if fails >= c.opts.Fall {
			b.SetHealthy(false)
			c.log.Warn("backend is unhealthy",
				"backend", b.URL.Redacted(), "consecutive_failures", fails, "error", err)
			fails = 0
		}
	}
}

// httpProbe sends GET to the backend URL joined with opts.Path. Only a 2xx
// status passes; 3xx (not followed), other statuses, errors and timeouts fail.
func (c *Checker) httpProbe(ctx context.Context, b *backend.Backend) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.URL.JoinPath(c.opts.Path).String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.CopyN(io.Discard, resp.Body, maxDrain)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}
