// Package server runs an http.Handler on a listener and drains in-flight
// requests on shutdown (ARCHITECTURE.md §8). It knows nothing about proxying
// or health; it imports only the standard library.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Options configures Run. The caller passes values that already passed config
// validation; Run applies no defaults.
type Options struct {
	// ReadHeaderTimeout bounds reading request headers (slow-header protection).
	ReadHeaderTimeout time.Duration
	// IdleTimeout bounds how long a keep-alive connection may sit idle.
	IdleTimeout time.Duration
	// ShutdownTimeout is how long the drain may take after cancel. Zero means
	// an immediate forced close: there is no defaulting, that is the config
	// layer's job.
	ShutdownTimeout time.Duration
	// Logger receives shutdown logs and http.Server's internal errors. Nil
	// means slog.Default().
	Logger *slog.Logger

	// hooks lets tests in this package observe the drain. It is unexported
	// so cmd/lb can't set it; nil means no hooks.
	hooks *testHooks
}

// testHooks are called synchronously from Run's goroutines; a hook must not
// block. Every field may be nil.
type testHooks struct {
	// onConnState runs after the tracker recorded a connection's new state.
	onConnState func(net.Conn, http.ConnState)
	// onFirstRead runs once per connection, when the server first reads a
	// byte from it.
	onFirstRead func(net.Conn)
	// onDrainReady runs after drain step 4: the listener is closed, Serve
	// has returned, and idle and silent connections are closed.
	onDrainReady func()
}

// newServer builds the http.Server. There is deliberately no WriteTimeout: it
// would cut off long or streaming responses (§8). Server errors go to the
// logger via slog.NewLogLogger so they share its format and destination.
func newServer(h http.Handler, opts Options) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: opts.ReadHeaderTimeout,
		IdleTimeout:       opts.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(logger(opts).Handler(), slog.LevelError),
	}
}

func logger(opts Options) *slog.Logger {
	if opts.Logger == nil {
		return slog.Default()
	}
	return opts.Logger
}

// drainPollInterval is how often the drain re-checks for busy connections,
// like http.Server.Shutdown's own polling loop (whose interval caps at 500ms;
// ours is fixed and short because the wait usually ends within a request).
const drainPollInterval = 5 * time.Millisecond

// trackedConn records whether any byte has been read from the connection.
// A StateNew connection with no byte read is silent (closed at drain start);
// one with a byte read has a request on the way (waited for). §8.
type trackedConn struct {
	net.Conn
	read        atomic.Bool
	onFirstRead func(net.Conn)
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && !c.read.Load() && c.read.CompareAndSwap(false, true) && c.onFirstRead != nil {
		c.onFirstRead(c)
	}
	return n, err
}

// CloseWrite delegates to the real connection. net/http half-closes through
// a closeWriter type assertion before closing, which avoids a reset that
// could discard the response; the wrapper must not hide that method.
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// trackingListener wraps every accepted connection in a trackedConn.
type trackingListener struct {
	net.Listener
	onFirstRead func(net.Conn)
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &trackedConn{Conn: c, onFirstRead: l.onFirstRead}, nil
}

// tracker records each connection's current state from http.Server.ConnState.
type tracker struct {
	mu       sync.Mutex
	conns    map[*trackedConn]http.ConnState
	draining atomic.Bool
	onState  func(net.Conn, http.ConnState)
}

func newTracker(hooks *testHooks) *tracker {
	t := &tracker{conns: make(map[*trackedConn]http.ConnState)}
	if hooks != nil {
		t.onState = hooks.onConnState
	}
	return t
}

// connState is the http.Server.ConnState hook. Once the drain has started, a
// connection that becomes idle is closed here, so it can't take another
// request.
func (t *tracker) connState(nc net.Conn, st http.ConnState) {
	c, ok := nc.(*trackedConn)
	if !ok {
		return
	}
	t.mu.Lock()
	switch st {
	case http.StateClosed, http.StateHijacked:
		delete(t.conns, c)
	default:
		t.conns[c] = st
	}
	// Read under the lock: closeIdleAndSilent sets draining before taking
	// the lock, so a connection is either seen Idle there or closed here.
	closeNow := st == http.StateIdle && t.draining.Load()
	t.mu.Unlock()
	if closeNow {
		_ = c.Close()
	}
	if t.onState != nil {
		t.onState(nc, st)
	}
}

// closeIdleAndSilent closes every connection that is idle, or new with no
// byte read (drain step 4).
func (t *tracker) closeIdleAndSilent() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for c, st := range t.conns {
		if st == http.StateIdle || (st == http.StateNew && !c.read.Load()) {
			_ = c.Close()
		}
	}
}

// busy reports whether any connection is new (a request may be on the way)
// or active (a request is being served).
func (t *tracker) busy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, st := range t.conns {
		if st == http.StateNew || st == http.StateActive {
			return true
		}
	}
	return false
}

// closeWhenDraining sets Connection: close on every response that starts
// once the drain has begun, so net/http closes the connection after it. This
// is used instead of SetKeepAlivesEnabled(false), which resets partial-header
// connections older than 5 s (§8).
func closeWhenDraining(h http.Handler, draining *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		h.ServeHTTP(w, r)
	})
}

// Run serves h on ln until ctx is canceled, then drains (§8): it stops
// accepting, closes idle and silent connections, waits for requests in
// flight, including ones whose headers finish during the drain, and answers
// each with Connection: close. It returns nil after a clean drain. If the
// drain exceeds ShutdownTimeout it closes the remaining connections and
// returns an error wrapping context.DeadlineExceeded. A serve error before
// cancel is returned as-is.
func Run(ctx context.Context, ln net.Listener, h http.Handler, opts Options) error {
	log := logger(opts)
	hooks := opts.hooks
	if hooks == nil {
		hooks = &testHooks{}
	}
	tr := newTracker(hooks)
	srv := newServer(closeWhenDraining(h, &tr.draining), opts)
	srv.ConnState = tr.connState
	tl := &trackingListener{Listener: ln, onFirstRead: hooks.onFirstRead}

	// Set only after cancel, right before Run closes the listener itself;
	// Serve's error is then expected and reported as nil.
	var closedByUs atomic.Bool
	// Buffered so the serve goroutine can always report and exit.
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(tl)
		if closedByUs.Load() {
			// A real Accept failure racing with our close is dropped too:
			// lb is stopping anyway.
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		// Serve already closed the listener; close tracked connections too.
		_ = srv.Close()
		return err
	case <-ctx.Done():
	}

	// Step 1: one deadline for the whole drain; nothing extends it.
	log.Info("shutdown started")
	start := time.Now()
	// WithoutCancel: ctx is already canceled, and deriving the deadline from
	// it would end the drain at once.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.ShutdownTimeout)
	defer cancel()

	// Step 2: stop accepting. Once Serve has returned, every accepted
	// connection has had its StateNew hook, so step 4 can't miss one.
	tr.draining.Store(true)
	closedByUs.Store(true)
	_ = tl.Close()
	<-serveErr

	// Step 3: no SetKeepAlivesEnabled(false) or Shutdown yet. Both close
	// StateNew connections older than 5 s as idle, resetting a client that is
	// still sending headers (§8).

	// Step 4: a silent or idle connection never holds the drain.
	tr.closeIdleAndSilent()
	if hooks.onDrainReady != nil {
		hooks.onDrainReady()
	}

	// Step 5: wait for partial-header and active connections.
	waitQuiet(sctx, tr)

	// Step 6: Shutdown with the same deadline. If the deadline has passed,
	// the drain did not finish in time even if Shutdown returned nil: with
	// an expired context it may still have closed an old partial-header
	// connection as idle.
	err := srv.Shutdown(sctx)
	if err == nil {
		err = sctx.Err()
	}
	if err != nil {
		log.Warn("shutdown timed out, forcing close", "error", err)
		_ = srv.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("drained", "elapsed", time.Since(start))
	return nil
}

// waitQuiet polls until no connection is new or active, or ctx is done.
func waitQuiet(ctx context.Context, tr *tracker) {
	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()
	for tr.busy() {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
