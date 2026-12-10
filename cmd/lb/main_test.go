package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/config"
	"github.com/mikefodor/LoadBalancer/internal/health"
	"github.com/mikefodor/LoadBalancer/internal/testutil"
)

// waitTimeout bounds every wait in these tests, so a broken ordering fails
// instead of hanging until the package timeout.
const waitTimeout = 5 * time.Second

// writeConfig writes cfg as JSON to a temp file and returns its path.
func writeConfig(t *testing.T, cfg map[string]any) string {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lb.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// baseConfig returns a config on 127.0.0.1:0 for the given backends. With a
// 1h interval and rise 10, only the startup round can make a backend healthy.
func baseConfig(backends ...string) map[string]any {
	bs := make([]map[string]any, 0, len(backends))
	for _, b := range backends {
		bs = append(bs, map[string]any{"url": b})
	}
	return map[string]any{
		"listen":   "127.0.0.1:0",
		"backends": bs,
		"health_check": map[string]any{
			"path":     "/healthz",
			"interval": "1h",
			"timeout":  "2s",
			"rise":     10,
		},
	}
}

// running is a run call in a goroutine.
type running struct {
	addrs  chan net.Addr // receives the address from onListening
	errc   chan error    // receives run's result
	cancel context.CancelFunc
}

// startRun starts run with -config path in a goroutine. Cleanup cancels it
// and waits for it to return.
func startRun(t *testing.T, path string) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &running{addrs: make(chan net.Addr, 1), errc: make(chan error, 1), cancel: cancel}
	go func() {
		r.errc <- run(ctx, []string{"-config", path}, func(a net.Addr) { r.addrs <- a })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.errc:
		case <-time.After(waitTimeout):
			t.Error("run did not return after cancel")
		}
	})
	return r
}

func (r *running) addr(t *testing.T) string {
	t.Helper()
	select {
	case a := <-r.addrs:
		return a.String()
	case err := <-r.errc:
		r.errc <- err // let cleanup see it
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitTimeout):
		t.Fatal("onListening was not called")
	}
	return ""
}

// wait cancels nothing; it waits for run's result.
func (r *running) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-r.errc:
		r.errc <- err // let cleanup see it
		return err
	case <-time.After(waitTimeout):
		t.Fatal("run did not return")
		return nil
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// okBackend answers 200 with id on every path, including the health path.
func okBackend(t *testing.T, id string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, id)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestOptionsFromConfig(t *testing.T) {
	t.Parallel()
	d := func(n int) config.Duration { return config.Duration{Duration: time.Duration(n) * time.Millisecond} }
	cfg := &config.Config{
		HealthCheck: config.HealthCheck{Path: "/hc", Interval: d(1), Timeout: d(2), Rise: 3, Fall: 4},
		Timeouts: config.Timeouts{
			Dial: d(5), ResponseHeader: d(6), ReadHeader: d(7), Idle: d(8), BackendIdle: d(9),
		},
		ShutdownTimeout: d(10),
	}
	log := slog.New(slog.DiscardHandler)

	p := proxyOptions(cfg, log)
	if p.DialTimeout != 5*time.Millisecond || p.ResponseHeaderTimeout != 6*time.Millisecond ||
		p.BackendIdleTimeout != 9*time.Millisecond || p.DialContext != nil || p.Logger != log {
		t.Errorf("proxyOptions = %+v", p)
	}
	s := serverOptions(cfg, log)
	if s.ReadHeaderTimeout != 7*time.Millisecond || s.IdleTimeout != 8*time.Millisecond ||
		s.ShutdownTimeout != 10*time.Millisecond || s.Logger != log {
		t.Errorf("serverOptions = %+v", s)
	}
	h := checkerOptions(cfg, log)
	if h.Path != "/hc" || h.Interval != 1*time.Millisecond || h.Timeout != 2*time.Millisecond ||
		h.Rise != 3 || h.Fall != 4 || h.Logger != log {
		t.Errorf("checkerOptions = %+v", h)
	}
}

// TestMappedDurationsNonZero guards the #7 review note: a zero duration means
// "no timeout" in Go, so none may reach the components.
func TestMappedDurationsNonZero(t *testing.T) {
	t.Parallel()
	full := map[string]any{
		"listen":   "127.0.0.1:0",
		"backends": []map[string]any{{"url": "http://127.0.0.1:9"}},
		"health_check": map[string]any{
			"path": "/hc", "interval": "3s", "timeout": "1s", "rise": 1, "fall": 1,
		},
		"timeouts": map[string]any{
			"dial": "1s", "response_header": "2s", "read_header": "3s", "idle": "4s", "backend_idle": "5s",
		},
		"shutdown_timeout": "6s",
	}
	tests := []struct {
		name string
		cfg  map[string]any
	}{
		{"defaults", map[string]any{
			"listen":       "127.0.0.1:0",
			"backends":     []map[string]any{{"url": "http://127.0.0.1:9"}},
			"health_check": map[string]any{"path": "/hc"},
		}},
		{"full", full},
	}
	durType := reflect.TypeFor[time.Duration]()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := config.Load(writeConfig(t, tt.cfg))
			if err != nil {
				t.Fatal(err)
			}
			log := slog.New(slog.DiscardHandler)
			for _, opts := range []any{proxyOptions(cfg, log), serverOptions(cfg, log), checkerOptions(cfg, log)} {
				v := reflect.ValueOf(opts)
				for i := range v.NumField() {
					f := v.Type().Field(i)
					if f.Type != durType {
						continue
					}
					if got := time.Duration(v.Field(i).Int()); got <= 0 {
						t.Errorf("%s.%s = %s, want > 0", v.Type(), f.Name, got)
					}
				}
			}
		})
	}
}

func TestRunInvalidConfig(t *testing.T) {
	t.Parallel()
	valid := baseConfig("http://127.0.0.1:9")
	noPath := baseConfig("http://127.0.0.1:9")
	noPath["health_check"] = map[string]any{"interval": "1h"}
	badURL := baseConfig("ftp://127.0.0.1:9")

	tests := []struct {
		name string
		args func(t *testing.T) []string
		want string // substring of the error; "" means any error
	}{
		{"missing health_check.path", func(t *testing.T) []string {
			return []string{"-config", writeConfig(t, noPath)}
		}, "health_check.path"},
		{"bad backend url", func(t *testing.T) []string {
			return []string{"-config", writeConfig(t, badURL)}
		}, "backends[0].url"},
		{"missing file", func(t *testing.T) []string {
			return []string{"-config", filepath.Join(t.TempDir(), "absent.json")}
		}, "absent.json"},
		{"missing -config", func(t *testing.T) []string { return nil }, "-config"},
		{"unknown flag", func(t *testing.T) []string { return []string{"-bogus"} }, "bogus"},
		{"extra argument", func(t *testing.T) []string {
			return []string{"-config", writeConfig(t, valid), "extra"}
		}, "extra"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var listened atomic.Bool
			ctx, onListen := stopOnListen(t, &listened)
			err := run(ctx, tt.args(t), onListen)
			if err == nil {
				t.Fatal("run returned nil, want an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
			if listened.Load() {
				t.Error("onListening was called")
			}
		})
	}
}

// stopOnListen is for tests that call run synchronously and expect it never
// to listen. Its callback records the call and cancels the returned context,
// so a regression that does listen makes run return instead of serving until
// the package timeout.
func stopOnListen(t *testing.T, listened *atomic.Bool) (context.Context, func(net.Addr)) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return ctx, func(net.Addr) {
		listened.Store(true)
		cancel()
	}
}

func TestRunHelp(t *testing.T) {
	t.Parallel()
	var listened atomic.Bool
	ctx, onListen := stopOnListen(t, &listened)
	if err := run(ctx, []string{"-h"}, onListen); err != nil {
		t.Fatalf("run -h = %v, want nil", err)
	}
	if listened.Load() {
		t.Error("onListening was called")
	}
}

// blockingHealth is a backend whose health path reports each probe on
// started and then blocks until release is closed or the probe is canceled.
// Other paths answer 200 "ok".
func blockingHealth(t *testing.T) (srv *httptest.Server, started <-chan struct{}, release func()) {
	t.Helper()
	st := make(chan struct{}, 1)
	rel := make(chan struct{})
	var once sync.Once
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			_, _ = io.WriteString(w, "ok")
			return
		}
		select {
		case st <- struct{}{}:
		default:
		}
		select {
		case <-rel:
		case <-r.Context().Done():
		}
	}))
	releaseFn := func() { once.Do(func() { close(rel) }) }
	t.Cleanup(srv.Close)
	t.Cleanup(releaseFn) // runs before srv.Close, so Close never waits on a handler
	return srv, st, releaseFn
}

func TestRunCanceledDuringInit(t *testing.T) {
	t.Parallel()
	be, started, _ := blockingHealth(t)
	cfg := baseConfig(be.URL)
	cfg["health_check"].(map[string]any)["timeout"] = "1m"

	r := startRun(t, writeConfig(t, cfg))
	select {
	case <-started:
	case <-time.After(waitTimeout):
		t.Fatal("startup probe never arrived")
	}
	r.cancel()
	if err := r.wait(t); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}
	select {
	case a := <-r.addrs:
		t.Fatalf("onListening was called with %s", a)
	default:
	}
}

func TestRunListenPortInUse(t *testing.T) {
	t.Parallel()
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	be := okBackend(t, "a")
	cfg := baseConfig(be.URL)
	cfg["listen"] = held.Addr().String()

	var listened atomic.Bool
	ctx, onListen := stopOnListen(t, &listened)
	err = run(ctx, []string{"-config", writeConfig(t, cfg)}, onListen)
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("run = %v, want a listen error", err)
	}
	if listened.Load() {
		t.Error("onListening was called")
	}
}

// slowBackend answers the health path at once and holds /slow until release
// is closed or the request is canceled, reporting on inFlight when it arrives.
// probes counts health probes.
func slowBackend(t *testing.T) (srv *httptest.Server, inFlight <-chan struct{}, release func(), probes *atomic.Int64) {
	t.Helper()
	in := make(chan struct{}, 1)
	rel := make(chan struct{})
	var once sync.Once
	probes = new(atomic.Int64)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			probes.Add(1)
			return
		}
		in <- struct{}{}
		select {
		case <-rel:
			_, _ = io.WriteString(w, "slow")
		case <-r.Context().Done():
		}
	}))
	releaseFn := func() { once.Do(func() { close(rel) }) }
	t.Cleanup(srv.Close)
	t.Cleanup(releaseFn)
	return srv, in, releaseFn, probes
}

// waitInFlight waits until the GET /slow whose result is res reaches the
// backend. It fails the test if the request finishes first (for example, a
// 503 because no backend is healthy) or nothing arrives within waitTimeout.
func waitInFlight(t *testing.T, inFlight <-chan struct{}, res <-chan error) {
	t.Helper()
	select {
	case <-inFlight:
	case err := <-res:
		t.Fatalf("GET /slow finished before reaching the backend: %v", err)
	case <-time.After(waitTimeout):
		t.Fatal("GET /slow did not reach the backend")
	}
}

// startSlowGet sends GET addr/slow in a goroutine and returns its result.
func startSlowGet(addr string) <-chan error {
	res := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/slow")
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
			if err == nil && resp.StatusCode != http.StatusOK {
				err = errors.New(resp.Status)
			}
		}
		res <- err
	}()
	return res
}

func TestRunShutdownTimeout(t *testing.T) {
	t.Parallel()
	be, inFlight, _, _ := slowBackend(t)
	cfg := baseConfig(be.URL)
	cfg["shutdown_timeout"] = "50ms"

	r := startRun(t, writeConfig(t, cfg))
	addr := r.addr(t)
	waitInFlight(t, inFlight, startSlowGet(addr))
	r.cancel()
	if err := r.wait(t); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run = %v, want context.DeadlineExceeded", err)
	}
}

func TestRunStartupRoundBeforeListen(t *testing.T) {
	t.Parallel()
	be, started, release := blockingHealth(t)
	r := startRun(t, writeConfig(t, baseConfig(be.URL)))

	select {
	case <-started:
	case <-time.After(waitTimeout):
		t.Fatal("startup probe never arrived")
	}
	select {
	case a := <-r.addrs:
		t.Fatalf("listening on %s while the startup round is still running", a)
	default:
	}
	release()
	addr := r.addr(t)
	// Interval 1h and rise 10: only the startup round can have made the
	// backend healthy, so the first request must already succeed.
	if code, _ := get(t, "http://"+addr+"/"); code != http.StatusOK {
		t.Fatalf("first request = %d, want 200", code)
	}
}

// TestRunCheckerStopsAfterDrain is not parallel: it replaces the package-level
// runChecker hook, which other tests calling run would also pick up.
func TestRunCheckerStopsAfterDrain(t *testing.T) {
	be, inFlight, release, probes := slowBackend(t)
	cfg := baseConfig(be.URL)
	cfg["health_check"] = map[string]any{"path": "/healthz", "interval": "50ms", "timeout": "25ms"}
	hook := hookRunChecker(t)

	r := startRun(t, writeConfig(t, cfg))
	// On failure, open the gate before startRun's cleanup waits for run.
	t.Cleanup(func() {
		select {
		case <-hook.gate:
		default:
			close(hook.gate)
		}
	})
	t.Cleanup(release) // on failure, before startRun's cleanup waits for the drain
	addr := r.addr(t)
	res := startSlowGet(addr)
	waitInFlight(t, inFlight, res)
	r.cancel()

	// (a) The checker keeps probing during the drain.
	after := probes.Load()
	testutil.WaitFor(t, func() bool { return probes.Load() >= after+2 }, waitTimeout)

	release()
	if err := <-res; err != nil {
		t.Fatalf("in-flight request: %v", err)
	}

	// (b) run waits for the checker goroutine. The hook holds that goroutine
	// open after Checker.Run returns, so run must not return until the gate
	// opens. Without the wait, run returns right after canceling checkerCtx,
	// well inside the observation window.
	select {
	case <-hook.returned:
	case <-time.After(waitTimeout):
		t.Fatal("Checker.Run did not return after the drain")
	}
	select {
	case err := <-r.errc:
		r.errc <- err
		t.Fatalf("run returned (%v) while the checker goroutine was still running", err)
	case <-time.After(gateWindow):
	}
	close(hook.gate)
	if err := r.wait(t); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}
}

// gateWindow is how long TestRunCheckerStopsAfterDrain watches for run
// returning too early. It bounds only the failure case: a correct run cannot
// return while the gate is shut, however long the window.
const gateWindow = 200 * time.Millisecond

// checkerHook replaces runChecker for one test. After the real Checker.Run
// returns it closes returned, then blocks the checker goroutine until gate
// is closed.
type checkerHook struct {
	returned chan struct{}
	gate     chan struct{}
}

func hookRunChecker(t *testing.T) *checkerHook {
	t.Helper()
	h := &checkerHook{returned: make(chan struct{}), gate: make(chan struct{})}
	orig := runChecker
	runChecker = func(c *health.Checker, ctx context.Context) {
		orig(c, ctx)
		close(h.returned)
		<-h.gate
	}
	t.Cleanup(func() { runChecker = orig })
	return h
}

func TestEndToEndRoundRobin(t *testing.T) {
	t.Parallel()
	a, b := okBackend(t, "a"), okBackend(t, "b")
	r := startRun(t, writeConfig(t, baseConfig(a.URL, b.URL)))
	addr := r.addr(t)

	seen := map[string]bool{}
	prev := ""
	for i := range 4 {
		code, body := get(t, "http://"+addr+"/")
		if code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, code)
		}
		if body == prev {
			t.Errorf("request %d went to %q again, want alternation", i, body)
		}
		prev = body
		seen[body] = true
	}
	if !seen["a"] || !seen["b"] {
		t.Errorf("backends seen = %v, want both a and b", seen)
	}
}

func TestEndToEndAllUnhealthy(t *testing.T) {
	t.Parallel()
	failing := func() *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, "should not be reached")
		}))
		t.Cleanup(s.Close)
		return s
	}
	a, b := failing(), failing()
	r := startRun(t, writeConfig(t, baseConfig(a.URL, b.URL)))
	addr := r.addr(t)

	if code, _ := get(t, "http://"+addr+"/"); code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", code)
	}
}
