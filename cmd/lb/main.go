// Command lb is the HTTP load balancer. It loads the JSON config named by
// -config, wires the components together and owns the startup and shutdown
// ordering (ARCHITECTURE.md §8).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/mikefodor/LoadBalancer/internal/backend"
	"github.com/mikefodor/LoadBalancer/internal/balancer"
	"github.com/mikefodor/LoadBalancer/internal/config"
	"github.com/mikefodor/LoadBalancer/internal/health"
	"github.com/mikefodor/LoadBalancer/internal/proxy"
	"github.com/mikefodor/LoadBalancer/internal/server"
)

// runChecker runs the periodic health checks. It is a variable only as a test
// hook: TestRunCheckerStopsAfterDrain wraps it to hold the checker goroutine
// open and prove that run waits for it (a goroutine-stack scan was too
// scheduler-dependent to catch a missing wait reliably).
var runChecker = (*health.Checker).Run

func main() {
	// main prints the error itself because the logger is created inside run.
	if err := run(context.Background(), os.Args[1:], nil); err != nil {
		fmt.Fprintln(os.Stderr, "lb:", err)
		os.Exit(1)
	}
}

// run loads the config named in args, starts the load balancer and blocks
// until ctx is canceled or SIGINT/SIGTERM arrives, then drains. onListening,
// if non-nil, receives the listener's address once it accepts connections;
// tests use it to learn the port chosen for "127.0.0.1:0".
func run(ctx context.Context, args []string, onListening func(net.Addr)) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling as soon as the first signal (or any
	// cancel) arrives, so a second Ctrl-C kills instead of waiting out the drain.
	context.AfterFunc(ctx, stop)

	log := newLogger()

	path, err := parseFlags(args)
	if errors.Is(err, flag.ErrHelp) {
		return nil // -h: usage was printed, which is a success
	}
	if err != nil {
		return err
	}

	cfg, err := config.Load(path)
	if err != nil {
		return err // already names the field
	}

	pool, err := newPool(cfg)
	if err != nil {
		return err
	}
	bal := &balancer.RoundRobin{}
	checker := health.New(pool, checkerOptions(cfg, log))
	handler := proxy.New(pool, bal, proxyOptions(cfg, log))

	checker.Init(ctx)
	if ctx.Err() != nil {
		// A signal during the startup round: exit cleanly without listening.
		return nil
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}
	log.Info("listening", "addr", ln.Addr().String())
	if onListening != nil {
		onListening(ln.Addr())
	}

	// The checker's context is detached from signals and canceled only after
	// the drain, so requests during the drain are still routed by current health.
	checkerCtx, cancelChecker := context.WithCancel(context.WithoutCancel(ctx))
	checkerDone := make(chan struct{})
	go func() {
		defer close(checkerDone)
		runChecker(checker, checkerCtx)
	}()

	err = server.Run(ctx, ln, handler, serverOptions(cfg, log))
	cancelChecker()
	<-checkerDone
	return err
}

// newLogger returns the process logger: text to stderr at info level. It is
// passed explicitly to every component rather than set as slog's default.
func newLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// parseFlags parses args and returns the -config path. It returns
// flag.ErrHelp for -h, after printing usage.
func parseFlags(args []string) (string, error) {
	fs := flag.NewFlagSet("lb", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	path := fs.String("config", "", "path to the JSON config file (required)")
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected arguments: %q", fs.Args())
	}
	if *path == "" {
		return "", errors.New("-config is required")
	}
	return *path, nil
}

// newPool builds the backend pool. Config validation has already checked the
// URLs, but a parse error is still returned rather than ignored.
func newPool(cfg *config.Config) (*backend.Pool, error) {
	bs := make([]*backend.Backend, 0, len(cfg.Backends))
	for i, b := range cfg.Backends {
		u, err := url.Parse(b.URL)
		if err != nil {
			return nil, fmt.Errorf("backends[%d].url: %w", i, err)
		}
		bs = append(bs, backend.New(u))
	}
	return backend.NewPool(bs...), nil
}

// proxyOptions maps every transport timeout from the validated config, which
// guarantees each is > 0, so a zero ("no timeout") never reaches proxy.New.
func proxyOptions(cfg *config.Config, log *slog.Logger) proxy.Options {
	return proxy.Options{
		DialTimeout:           cfg.Timeouts.Dial.Duration,
		ResponseHeaderTimeout: cfg.Timeouts.ResponseHeader.Duration,
		BackendIdleTimeout:    cfg.Timeouts.BackendIdle.Duration,
		Logger:                log,
	}
}

func serverOptions(cfg *config.Config, log *slog.Logger) server.Options {
	return server.Options{
		ReadHeaderTimeout: cfg.Timeouts.ReadHeader.Duration,
		IdleTimeout:       cfg.Timeouts.Idle.Duration,
		ShutdownTimeout:   cfg.ShutdownTimeout.Duration,
		Logger:            log,
	}
}

func checkerOptions(cfg *config.Config, log *slog.Logger) health.Options {
	hc := cfg.HealthCheck
	return health.Options{
		Path:     hc.Path,
		Interval: hc.Interval.Duration,
		Timeout:  hc.Timeout.Duration,
		Rise:     hc.Rise,
		Fall:     hc.Fall,
		Logger:   log,
	}
}
