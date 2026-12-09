// Package proxy forwards each request to one backend chosen by the balancer
// (ARCHITECTURE.md §5).
package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/backend"
	"github.com/mikefodor/LoadBalancer/internal/balancer"
)

// Options configures the shared transport to the backends.
type Options struct {
	DialTimeout           time.Duration
	ResponseHeaderTimeout time.Duration
	BackendIdleTimeout    time.Duration

	// DialContext overrides the default dialer. Tests use it to inject
	// synthetic dial errors.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// Handler is an http.Handler that proxies to the pool's healthy backends.
type Handler struct {
	pool      *backend.Pool
	bal       balancer.Balancer
	transport *http.Transport
	// dialer is the default dialer; nil when Options.DialContext overrides it.
	// Kept so tests can check its timeouts.
	dialer *net.Dialer
	logger *slog.Logger
	// proxies is read-only after New, so request goroutines need no lock.
	proxies map[*backend.Backend]*httputil.ReverseProxy
}

// New builds a Handler with one ReverseProxy per backend in pool, all
// sharing one transport.
func New(pool *backend.Pool, bal balancer.Balancer, opts Options) *Handler {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	dial := opts.DialContext
	var dialer *net.Dialer
	if dial == nil {
		dialer = &net.Dialer{Timeout: opts.DialTimeout, KeepAlive: 30 * time.Second}
		dial = dialer.DialContext
	}
	// Built from scratch rather than cloned from http.DefaultTransport so
	// every setting is deliberate (§5 Transport).
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dial,
		MaxIdleConnsPerHost:   64,
		MaxIdleConns:          0,
		IdleConnTimeout:       opts.BackendIdleTimeout,
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
	}

	h := &Handler{
		pool:      pool,
		bal:       bal,
		transport: tr,
		dialer:    dialer,
		logger:    opts.Logger,
		proxies:   make(map[*backend.Backend]*httputil.ReverseProxy),
	}
	for _, b := range pool.All() {
		h.proxies[b] = &httputil.ReverseProxy{
			// Rewrite, not Director: it strips hop-by-hop headers before our
			// code runs, so a client can't use Connection: to delete headers
			// we set. ErrorLog stays at its default.
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(b.URL) // also sets the outbound Host to the backend's
				// Rewrite strips incoming X-Forwarded-* first; copy the client's
				// chain back so SetXForwarded appends to it instead of replacing it.
				pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
				pr.SetXForwarded()
			},
			Transport: tr,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				h.errorHandler(b, w, r, err)
			},
		}
	}
	return h
}

// ServeHTTP forwards r to one healthy backend, or answers 503 if none is healthy.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cands := h.pool.Healthy()
	if len(cands) == 0 {
		http.Error(w, "no healthy backends", http.StatusServiceUnavailable)
		return
	}
	b, done := h.bal.Pick(cands)
	// Deferred before ReverseProxy runs so done fires exactly once even when
	// ReverseProxy panics with http.ErrAbortHandler; the panic still
	// propagates to http.Server.
	defer done()
	// v1 ignores connection upgrades (§5): forward a copy without Upgrade so
	// ReverseProxy never hijacks. The headers are cloned so the caller's
	// request is left untouched.
	r2 := *r
	r2.Header = r.Header.Clone()
	r2.Header.Del("Upgrade")
	h.proxies[b].ServeHTTP(w, &r2)
}

// errorHandler maps a failed backend round trip to a status (§5 Error
// mapping). It writes straight to w with no wrapper, so a 1xx already
// forwarded does not stop the 502/504.
func (h *Handler) errorHandler(b *backend.Backend, w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		h.logger.Debug("client gone", "backend", b.URL.String(), "err", err)
		return
	}
	code := http.StatusBadGateway
	var opErr *net.OpError
	var netErr net.Error
	switch {
	case errors.As(err, &opErr) && opErr.Op == "dial":
		// Checked before the timeout case: a dial timeout is 502, not 504.
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded):
		code = http.StatusGatewayTimeout
	}
	h.logger.Warn("backend error", "backend", b.URL.String(), "status", code, "err", err)
	http.Error(w, http.StatusText(code), code)
}
