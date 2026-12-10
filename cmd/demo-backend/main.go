// Command demo-backend is a dev-only HTTP server for trying out the load
// balancer (docs/smoke-test.md). Every path answers 200 with its name, so
// responses show which backend served a request.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownTimeout bounds the drain after SIGINT/SIGTERM. Requests here are
// instant, so this only matters for a stuck client.
const shutdownTimeout = 5 * time.Second

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, "demo-backend:", err)
		os.Exit(1)
	}
}

// run serves until ctx is canceled or SIGINT/SIGTERM arrives, then shuts down
// gracefully. Logs go to logw. onListening, if non-nil, receives the
// listener's address; tests use it with -addr 127.0.0.1:0.
func run(ctx context.Context, args []string, logw io.Writer, onListening func(net.Addr)) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fs := flag.NewFlagSet("demo-backend", flag.ContinueOnError)
	fs.SetOutput(logw)
	addr := fs.String("addr", "127.0.0.1:9001", "listen address")
	name := fs.String("name", "backend", "name returned in every response body")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %q", fs.Args())
	}

	logger := log.New(logw, *name+": ", log.LstdFlags)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", *addr, err)
	}
	logger.Printf("listening on %s", ln.Addr())
	if onListening != nil {
		onListening(ln.Addr())
	}

	srv := &http.Server{
		Handler:           handler(*name, logger),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          logger,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	logger.Print("shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// handler answers every request with 200 and "<name>\n", logging each one.
func handler(name string, logger *log.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.Printf("%s %s from %s", r.Method, r.URL.RequestURI(), r.RemoteAddr)
		_, _ = io.WriteString(w, name+"\n")
	})
}
