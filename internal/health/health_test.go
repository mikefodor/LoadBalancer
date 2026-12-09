package health

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/backend"
)

const (
	testInterval = 5 * time.Second
	testTimeout  = time.Second
	testRise     = 2
	testFall     = 3
)

var errProbe = errors.New("probe failed")

func mustBackend(t *testing.T, raw string) *backend.Backend {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return backend.New(u)
}

// lockedBuffer is a goroutine-safe log sink, so the test can read what the
// probe goroutines wrote without a data race.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func newLogger() (*slog.Logger, *lockedBuffer) {
	buf := &lockedBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

func testOptions(log *slog.Logger) Options {
	return Options{
		Path:     "/healthz",
		Interval: testInterval,
		Timeout:  testTimeout,
		Rise:     testRise,
		Fall:     testFall,
		Logger:   log,
	}
}

// probeCall is one probe the fake has received; the test answers it on reply.
type probeCall struct {
	b     *backend.Backend
	reply chan error
}

// fakeProbe returns a probe func that hands each call to the test and blocks
// until the test replies or the probe context ends.
func fakeProbe(calls chan<- probeCall) func(context.Context, *backend.Backend) error {
	return func(ctx context.Context, b *backend.Backend) error {
		reply := make(chan error)
		select {
		case calls <- probeCall{b: b, reply: reply}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-reply:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// answer receives the next probe call, replies with err, and waits until every
// goroutine in the bubble has acted on it.
func answer(t *testing.T, calls <-chan probeCall, err error) probeCall {
	t.Helper()
	c := <-calls
	c.reply <- err
	synctest.Wait()
	return c
}

func TestStateMachine(t *testing.T) {
	type step struct {
		err         error
		wantHealthy bool
	}
	tests := []struct {
		name        string
		startup     error
		wantStartup bool
		steps       []step
	}{
		{name: "startup pass makes healthy", startup: nil, wantStartup: true},
		{name: "startup fail makes unhealthy", startup: errProbe, wantStartup: false},
		{
			name: "unhealthy rises after rise passes", startup: errProbe, wantStartup: false,
			steps: []step{{nil, false}, {nil, true}},
		},
		{
			name: "fail in between resets pass count", startup: errProbe, wantStartup: false,
			steps: []step{{nil, false}, {errProbe, false}, {nil, false}, {nil, true}},
		},
		{
			name: "healthy falls after fall failures", startup: nil, wantStartup: true,
			steps: []step{{errProbe, true}, {errProbe, true}, {errProbe, false}},
		},
		{
			name: "pass in between resets fail count", startup: nil, wantStartup: true,
			steps: []step{
				{errProbe, true}, {errProbe, true}, {nil, true},
				{errProbe, true}, {errProbe, true}, {errProbe, false},
			},
		},
		{
			name: "full cycle down and up again", startup: nil, wantStartup: true,
			steps: []step{
				{errProbe, true}, {errProbe, true}, {errProbe, false},
				{nil, false}, {nil, true},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := mustBackend(t, "http://10.0.0.1:9000")
				log, _ := newLogger()
				c := New(backend.NewPool(b), testOptions(log))
				calls := make(chan probeCall)
				c.probe = fakeProbe(calls)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				initDone := make(chan struct{})
				go func() { c.Init(ctx); close(initDone) }()
				answer(t, calls, tt.startup)
				<-initDone
				if got := b.Healthy(); got != tt.wantStartup {
					t.Fatalf("after startup probe: Healthy() = %v, want %v", got, tt.wantStartup)
				}

				runDone := make(chan struct{})
				last := time.Now()
				go func() { c.Run(ctx); close(runDone) }()

				for i, s := range tt.steps {
					call := <-calls
					if got := time.Since(last); got != testInterval {
						t.Fatalf("step %d: probe came %v after the previous one, want %v", i, got, testInterval)
					}
					last = time.Now()
					if call.b != b {
						t.Fatalf("step %d: probe for %v, want %v", i, call.b.URL, b.URL)
					}
					call.reply <- s.err
					synctest.Wait()
					if got := b.Healthy(); got != s.wantHealthy {
						t.Fatalf("step %d (err=%v): Healthy() = %v, want %v", i, s.err, got, s.wantHealthy)
					}
				}

				cancel()
				<-runDone
				// synctest.Test itself fails if any goroutine started in the
				// bubble is still running when this function returns.
			})
		})
	}
}

func TestRunCancelDuringProbeKeepsState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := mustBackend(t, "http://10.0.0.1:9000")
		b.SetHealthy(true)
		log, buf := newLogger()
		opts := testOptions(log)
		opts.Fall = 1
		c := New(backend.NewPool(b), opts)
		calls := make(chan probeCall)
		c.probe = fakeProbe(calls)

		ctx, cancel := context.WithCancel(context.Background())
		runDone := make(chan struct{})
		go func() { c.Run(ctx); close(runDone) }()

		<-calls // probe in flight, never answered
		cancel()
		<-runDone
		if !b.Healthy() {
			t.Fatal("probe cut short by cancel marked the backend unhealthy")
		}
		if strings.Contains(buf.String(), "level=WARN") {
			t.Fatalf("unexpected warn log on shutdown:\n%s", buf.String())
		}
	})
}

func TestLogging(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := mustBackend(t, "http://10.0.0.1:9000")
		log, buf := newLogger()
		c := New(backend.NewPool(b), testOptions(log))
		calls := make(chan probeCall)
		c.probe = fakeProbe(calls)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		initDone := make(chan struct{})
		go func() { c.Init(ctx); close(initDone) }()
		answer(t, calls, errors.New("startup boom"))
		<-initDone

		out := buf.String()
		for _, want := range []string{
			`level=WARN msg="startup probe failed; backend starts unhealthy" backend=http://10.0.0.1:9000 error="startup boom"`,
			`level=WARN msg="no backend passed the startup probe; requests get 503 until one does" backends=1`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("Init log missing %q; got:\n%s", want, out)
			}
		}

		runDone := make(chan struct{})
		go func() { c.Run(ctx); close(runDone) }()

		// Already unhealthy: repeated failures are debug, not warn.
		answer(t, calls, errors.New("still down 1"))
		answer(t, calls, errors.New("still down 2"))
		out = buf.String()
		for _, want := range []string{
			`level=DEBUG msg="backend still unhealthy" backend=http://10.0.0.1:9000 error="still down 1"`,
			`level=DEBUG msg="backend still unhealthy" backend=http://10.0.0.1:9000 error="still down 2"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("Run log missing %q; got:\n%s", want, out)
			}
		}
		if n := strings.Count(out, "level=WARN"); n != 2 {
			t.Errorf("got %d warn lines after repeated failures, want only the 2 from Init:\n%s", n, out)
		}

		// Recovery: one warn line, carrying the rise count.
		answer(t, calls, nil)
		answer(t, calls, nil)
		want := `level=WARN msg="backend is healthy" backend=http://10.0.0.1:9000 consecutive_passes=2`
		if out := buf.String(); !strings.Contains(out, want) {
			t.Errorf("Run log missing %q; got:\n%s", want, out)
		}

		// Going down: one warn line, carrying the error that caused it.
		answer(t, calls, errors.New("fail 1"))
		answer(t, calls, errors.New("fail 2"))
		answer(t, calls, errors.New("unexpected status 503"))
		want = `level=WARN msg="backend is unhealthy" backend=http://10.0.0.1:9000 consecutive_failures=3 error="unexpected status 503"`
		out = buf.String()
		if !strings.Contains(out, want) {
			t.Errorf("Run log missing %q; got:\n%s", want, out)
		}
		if n := strings.Count(out, "level=WARN"); n != 4 {
			t.Errorf("got %d warn lines, want 4 (2 Init + 2 transitions):\n%s", n, out)
		}

		cancel()
		<-runDone
	})
}

func TestInitLogsPassAtInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := mustBackend(t, "http://10.0.0.1:9000")
		down := mustBackend(t, "http://10.0.0.2:9000")
		log, buf := newLogger()
		c := New(backend.NewPool(up, down), testOptions(log))
		c.probe = func(_ context.Context, b *backend.Backend) error {
			if b == down {
				return errProbe
			}
			return nil
		}
		c.Init(context.Background())
		if !up.Healthy() || down.Healthy() {
			t.Fatalf("Healthy() = %v, %v; want true, false", up.Healthy(), down.Healthy())
		}
		out := buf.String()
		want := `level=INFO msg="startup probe passed; backend starts healthy" backend=http://10.0.0.1:9000`
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q; got:\n%s", want, out)
		}
		if strings.Contains(out, "no backend passed") {
			t.Errorf("logged 'no backend passed' although one did:\n%s", out)
		}
	})
}

func TestInitEmptyPoolDoesNotWarn(t *testing.T) {
	log, buf := newLogger()
	New(backend.NewPool(), testOptions(log)).Init(context.Background())
	if out := buf.String(); out != "" {
		t.Fatalf("empty pool logged:\n%s", out)
	}
}

func TestInitTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Two backends: a sequential Init would take two timeouts.
		b1 := mustBackend(t, "http://10.0.0.1:9000")
		b2 := mustBackend(t, "http://10.0.0.2:9000")
		b1.SetHealthy(true) // prove Init overwrites it
		log, _ := newLogger()
		c := New(backend.NewPool(b1, b2), testOptions(log))
		c.probe = func(ctx context.Context, _ *backend.Backend) error {
			<-ctx.Done()
			return ctx.Err()
		}

		start := time.Now()
		c.Init(context.Background())
		if got := time.Since(start); got != testTimeout {
			t.Fatalf("Init took %v, want exactly one probe timeout (%v)", got, testTimeout)
		}
		if b1.Healthy() || b2.Healthy() {
			t.Fatal("backend whose probe timed out is healthy; want unhealthy")
		}
	})
}

func TestNewNilLoggerUsesDefault(t *testing.T) {
	c := New(backend.NewPool(), Options{})
	if c.log != slog.Default() {
		t.Fatal("nil Logger did not fall back to slog.Default()")
	}
}

func TestHTTPProbe(t *testing.T) {
	var okHits atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		okHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name    string
		handler http.HandlerFunc // nil: connection refused
		timeout time.Duration
		wantErr string // "" means pass
	}{
		{name: "200 passes", handler: func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}},
		{name: "204 passes", handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}},
		{name: "500 fails", wantErr: "unexpected status 500", handler: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}},
		{name: "302 fails and is not followed", wantErr: "unexpected status 302", handler: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ok", http.StatusFound)
		}},
		{name: "timeout fails", timeout: 50 * time.Millisecond, wantErr: "context deadline exceeded",
			handler: func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}},
		{name: "connection refused fails", wantErr: "connection refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			okHits.Store(0)
			var srvURL string
			if tt.handler == nil {
				srv := httptest.NewServer(http.NotFoundHandler())
				srvURL = srv.URL
				srv.Close()
			} else {
				m := http.NewServeMux()
				m.Handle("/ok", mux)
				m.HandleFunc("/healthz", tt.handler)
				srv := httptest.NewServer(m)
				defer srv.Close()
				srvURL = srv.URL
			}

			opts := testOptions(nil)
			if tt.timeout > 0 {
				opts.Timeout = tt.timeout
			}
			c := New(backend.NewPool(), opts)
			err := c.probeOnce(context.Background(), mustBackend(t, srvURL))
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("probe failed: %v; want pass", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("probe passed; want error containing %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("probe error = %v; want it to contain %q", err, tt.wantErr)
			}
			if n := okHits.Load(); n != 0 {
				t.Fatalf("redirect target was requested %d times; want 0", n)
			}
		})
	}
}

func TestHTTPProbeJoinsPath(t *testing.T) {
	tests := []struct {
		name     string
		basePath string
		path     string
		want     string
	}{
		{name: "no base path", basePath: "", path: "/healthz", want: "/healthz"},
		{name: "base path", basePath: "/api", path: "/healthz", want: "/api/healthz"},
		{name: "base path with trailing slash", basePath: "/api/", path: "/healthz", want: "/api/healthz"},
		{name: "nested health path", basePath: "/api", path: "/internal/health", want: "/api/internal/health"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got <- r.URL.Path
			}))
			defer srv.Close()

			opts := testOptions(nil)
			opts.Path = tt.path
			c := New(backend.NewPool(), opts)
			if err := c.probeOnce(context.Background(), mustBackend(t, srv.URL+tt.basePath)); err != nil {
				t.Fatalf("probe: %v", err)
			}
			if p := <-got; p != tt.want {
				t.Fatalf("backend saw path %q, want %q", p, tt.want)
			}
		})
	}
}

// countingBody is a finite response body that records how much was read and
// whether it was closed.
type countingBody struct {
	remaining int
	read      int
	closed    bool
}

func (b *countingBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.remaining)
	b.remaining -= n
	b.read += n
	return n, nil
}

func (b *countingBody) Close() error { b.closed = true; return nil }

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestHTTPProbeDrainIsBounded swaps the transport for one that returns a 1 MiB
// body, so the bytes read are counted exactly. A real socket would not do:
// kernel buffers absorb an unknown amount of what the server writes.
func TestHTTPProbeDrainIsBounded(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			body := &countingBody{remaining: 1 << 20}
			c := New(backend.NewPool(), testOptions(nil))
			c.client.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Body: body, Request: r, Header: http.Header{}}, nil
			})
			_ = c.probeOnce(context.Background(), mustBackend(t, "http://10.0.0.1:9000"))
			if body.read != maxDrain {
				t.Errorf("probe read %d body bytes; want exactly the %d-byte bound", body.read, maxDrain)
			}
			if !body.closed {
				t.Error("probe did not close the response body")
			}
		})
	}
}

func TestProbeClient(t *testing.T) {
	c := New(backend.NewPool(), testOptions(nil))
	tr, ok := c.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport is %T, want *http.Transport", c.client.Transport)
	}
	if tr == http.DefaultTransport {
		t.Fatal("probe client uses http.DefaultTransport; want its own")
	}
	if tr.Proxy != nil {
		t.Error("Transport.Proxy is set; want nil")
	}
	if !tr.DisableKeepAlives {
		t.Error("Transport.DisableKeepAlives is false; want true")
	}
	if c.client.Timeout != 0 {
		t.Errorf("Client.Timeout = %v; want 0 (the probe context sets the deadline)", c.client.Timeout)
	}
	if c.client.CheckRedirect == nil {
		t.Fatal("CheckRedirect is nil; redirects would be followed")
	}
	if err := c.client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Errorf("CheckRedirect returned %v; want http.ErrUseLastResponse", err)
	}

	// Each probe must open a new connection.
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	b := mustBackend(t, srv.URL)
	for i := range 2 {
		if err := c.probeOnce(context.Background(), b); err != nil {
			t.Fatalf("probe %d: %v", i, err)
		}
	}
	if n := conns.Load(); n != 2 {
		t.Fatalf("two probes opened %d connections; want 2", n)
	}
}

func TestDefaultProbeIsHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	b := mustBackend(t, srv.URL)
	log, _ := newLogger()
	c := New(backend.NewPool(b), testOptions(log))
	c.Init(context.Background())
	if !b.Healthy() {
		t.Fatal("Init with the default probe left a 200 backend unhealthy")
	}
}
