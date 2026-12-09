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

// Run serves h on ln until ctx is canceled, then drains in-flight requests.
// It returns nil after a clean drain. If the drain exceeds ShutdownTimeout it
// closes the remaining connections and returns an error wrapping the
// shutdown error. A serve error other than http.ErrServerClosed is returned
// as-is.
func Run(ctx context.Context, ln net.Listener, h http.Handler, opts Options) error {
	log := logger(opts)
	srv := newServer(h, opts)

	// Buffered so the serve goroutine can always report and exit.
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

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

	log.Info("shutdown started")
	start := time.Now()
	// WithoutCancel: ctx is already canceled, and deriving the deadline from
	// it would make Shutdown return at once without draining anything.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opts.ShutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(sctx); err != nil {
		log.Warn("shutdown timed out, forcing close", "error", err)
		_ = srv.Close()
		<-serveErr
		return fmt.Errorf("shutdown: %w", err)
	}
	// Shutdown makes Serve return ErrServerClosed; anything else is a real
	// serve failure that raced with the cancel and must not be dropped.
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	log.Info("drained", "elapsed", time.Since(start))
	return nil
}
