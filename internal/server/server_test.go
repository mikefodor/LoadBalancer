package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"go/build"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/testutil"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func noKeepAliveClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

func TestNewServer(t *testing.T) {
	srv := newServer(http.NotFoundHandler(), Options{ReadHeaderTimeout: time.Second, IdleTimeout: 2 * time.Second})
	if srv.ReadHeaderTimeout != time.Second {
		t.Errorf("ReadHeaderTimeout = %v", srv.ReadHeaderTimeout)
	}
	if srv.IdleTimeout != 2*time.Second {
		t.Errorf("IdleTimeout = %v", srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want 0", srv.WriteTimeout)
	}
	if srv.ErrorLog == nil {
		t.Error("ErrorLog is nil")
	}
}

func TestRunDrainsInFlight(t *testing.T) {
	ln := listen(t)
	addr := ln.Addr().String()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- Run(ctx, ln, h, Options{ShutdownTimeout: 5 * time.Second}) }()

	client := noKeepAliveClient()
	status := make(chan int, 1)
	go func() {
		resp, err := client.Get("http://" + addr)
		if err != nil {
			status <- -1
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}

	cancel()
	testutil.WaitFor(t, func() bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return true
		}
		c.Close()
		return false
	}, 5*time.Second)

	once.Do(func() { close(release) })
	select {
	case got := <-status:
		if got != http.StatusOK {
			t.Fatalf("in-flight status = %d, want 200", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestRunForcedClose(t *testing.T) {
	ln := listen(t)
	addr := ln.Addr().String()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})

	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() {
		runErr <- Run(ctx, ln, h, Options{ShutdownTimeout: 50 * time.Millisecond, Logger: log})
	}()

	reqErr := make(chan error, 1)
	go func() {
		resp, err := noKeepAliveClient().Get("http://" + addr)
		if err == nil {
			resp.Body.Close()
		}
		reqErr <- err
	}()
	<-started
	cancel()

	err := <-runErr
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want error wrapping DeadlineExceeded", err)
	}
	if err := <-reqErr; err == nil {
		t.Error("client request succeeded, want failure after forced close")
	}
	if out := buf.String(); !strings.Contains(out, "shutdown timed out, forcing close") {
		t.Errorf("log missing forced-close warning:\n%s", out)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type failingListener struct{ err error }

func (l failingListener) Accept() (net.Conn, error) { return nil, l.err }
func (l failingListener) Close() error              { return nil }
func (l failingListener) Addr() net.Addr            { return &net.TCPAddr{} }

func TestRunServeError(t *testing.T) {
	want := errors.New("accept broke")
	err := Run(context.Background(), failingListener{want}, http.NotFoundHandler(), Options{})
	if !errors.Is(err, want) {
		t.Fatalf("Run = %v, want %v", err, want)
	}
}

func TestNoForbiddenImports(t *testing.T) {
	pkg, err := build.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"/internal/health", "/internal/proxy", "/internal/backend", "/internal/balancer"}
	for _, imp := range append(pkg.Imports, pkg.TestImports...) {
		for _, f := range forbidden {
			if strings.HasSuffix(imp, f) {
				t.Errorf("server imports forbidden package %s", imp)
			}
		}
	}
}

// recorder collects the drain hooks so tests wait on server state, not time.
type recorder struct {
	mu         sync.Mutex
	states     map[net.Conn]http.ConnState
	newUnix    map[net.Conn]int64
	firstRead  chan net.Conn
	drainReady chan struct{}
}

func newRecorder() *recorder {
	return &recorder{
		states:     make(map[net.Conn]http.ConnState),
		newUnix:    make(map[net.Conn]int64),
		firstRead:  make(chan net.Conn, 16),
		drainReady: make(chan struct{}),
	}
}

func (r *recorder) hooks() *testHooks {
	return &testHooks{
		onConnState: func(c net.Conn, st http.ConnState) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.states[c] = st
			if st == http.StateNew {
				r.newUnix[c] = time.Now().Unix()
			}
		},
		onFirstRead: func(c net.Conn) {
			select {
			case r.firstRead <- c:
			default:
			}
		},
		onDrainReady: func() { close(r.drainReady) },
	}
}

// has reports whether some connection's latest state is st.
func (r *recorder) has(st http.ConnState) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.states {
		if s == st {
			return true
		}
	}
	return false
}

// newSince returns the Unix second of the only connection's StateNew hook.
func (r *recorder) newSince(t *testing.T) int64 {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.newUnix) != 1 {
		t.Fatalf("%d connections recorded, want 1", len(r.newUnix))
	}
	for _, u := range r.newUnix {
		return u
	}
	return 0
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// startRun runs Run in a goroutine and returns the address, the cancel for
// its ctx and a channel that receives Run's result.
func startRun(t *testing.T, h http.Handler, opts Options) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runErr := make(chan error, 1)
	go func() { runErr <- Run(ctx, ln, h, opts) }()
	return ln.Addr().String(), cancel, runErr
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func write(t *testing.T, c net.Conn, s string) {
	t.Helper()
	if _, err := io.WriteString(c, s); err != nil {
		t.Fatalf("write %q: %v", s, err)
	}
}

const partialHeaders = "GET / HTTP/1.1\r\nHost: x\r\n"

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, "ok")
})

// finishLateRequest cancels the server while c holds partial headers that
// the server has read, finishes the headers once the drain has started, and
// asserts a complete 200 with Connection: close followed by EOF.
func finishLateRequest(t *testing.T, c net.Conn, rec *recorder, cancel context.CancelFunc, wantBody string) {
	t.Helper()
	cancel()
	recv(t, rec.drainReady, "drain step 4")
	write(t, c, "\r\n")

	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	// http.ReadResponse moves Connection: close from Header to Close.
	if !resp.Close {
		t.Errorf("response lacks Connection: close; header = %v", resp.Header)
	}
	if string(body) != wantBody {
		t.Errorf("body = %q, want %q", body, wantBody)
	}
	if n, err := br.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf("after response: read n=%d err=%v, want 0 and EOF", n, err)
	}
}

func waitRun(t *testing.T, runErr <-chan error) error {
	t.Helper()
	return recv(t, runErr, "Run to return")
}

func TestRunServesLateHeaders(t *testing.T) {
	rec := newRecorder()
	addr, cancel, runErr := startRun(t, okHandler, Options{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})
	c := dial(t, addr)
	write(t, c, partialHeaders)
	recv(t, rec.firstRead, "server to read the partial headers")

	finishLateRequest(t, c, rec, cancel, "ok")
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}

// TestRunServesLateHeadersOldConnection guards against net/http's rule that
// a StateNew connection older than 5 s is idle: SetKeepAlivesEnabled(false)
// and Shutdown would reset this client. It takes about 7 s by design.
func TestRunServesLateHeadersOldConnection(t *testing.T) {
	rec := newRecorder()
	addr, cancel, runErr := startRun(t, okHandler, Options{
		ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})
	c := dial(t, addr)
	write(t, c, partialHeaders)
	recv(t, rec.firstRead, "server to read the partial headers")

	// A deliberate delay, not a wait for state: the connection must be
	// more than 5 whole seconds older than its StateNew time to net/http.
	old := time.Unix(rec.newSince(t)+7, 0)
	<-time.After(time.Until(old))

	finishLateRequest(t, c, rec, cancel, "ok")
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}

func TestRunLateHeadersThroughProxy(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "keep-alive")
		io.WriteString(w, "from backend")
	}))
	t.Cleanup(backend.Close)
	u, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}

	rec := newRecorder()
	addr, cancel, runErr := startRun(t, httputil.NewSingleHostReverseProxy(u), Options{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})
	c := dial(t, addr)
	write(t, c, partialHeaders)
	recv(t, rec.firstRead, "server to read the partial headers")

	finishLateRequest(t, c, rec, cancel, "from backend")
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}

// assertClosedWithoutResponse reads from c and expects the server to have
// closed it with nothing written.
func assertClosedWithoutResponse(t *testing.T, c net.Conn) {
	t.Helper()
	n, err := c.Read(make([]byte, 1))
	if n != 0 || (err != io.EOF && !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("read n=%d err=%v, want 0 bytes and EOF or reset", n, err)
	}
}

func TestRunClosesSilentConnection(t *testing.T) {
	rec := newRecorder()
	addr, cancel, runErr := startRun(t, okHandler, Options{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})
	c := dial(t, addr)
	testutil.WaitFor(t, func() bool { return rec.has(http.StateNew) }, 5*time.Second)

	start := time.Now()
	cancel()
	err := waitRun(t, runErr)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if elapsed >= time.Second {
		t.Errorf("Run took %v after cancel, want < 1s", elapsed)
	}
	assertClosedWithoutResponse(t, c)
}

func TestRunClosesIdleKeepAlive(t *testing.T) {
	rec := newRecorder()
	addr, cancel, runErr := startRun(t, okHandler, Options{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})
	c := dial(t, addr)
	write(t, c, partialHeaders+"\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.Close {
		t.Fatal("response before cancel has Connection: close, want keep-alive")
	}
	testutil.WaitFor(t, func() bool { return rec.has(http.StateIdle) }, 5*time.Second)

	start := time.Now()
	cancel()
	err = waitRun(t, runErr)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if elapsed >= time.Second {
		t.Errorf("Run took %v after cancel, want < 1s", elapsed)
	}
	if n, err := br.Read(make([]byte, 1)); n != 0 || (err != io.EOF && !errors.Is(err, syscall.ECONNRESET)) {
		t.Errorf("read n=%d err=%v, want 0 bytes and EOF or reset", n, err)
	}
}

func TestRunSharedDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})

	const shutdownTimeout = 300 * time.Millisecond
	rec := newRecorder()
	addr, cancel, runErr := startRun(t, h, Options{
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: shutdownTimeout, hooks: rec.hooks(),
	})

	stalled := dial(t, addr)
	write(t, stalled, partialHeaders)
	recv(t, rec.firstRead, "server to read the stalled partial headers")

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := noKeepAliveClient().Get("http://" + addr)
		if err == nil {
			resp.Body.Close()
		}
	}()
	recv(t, started, "slow handler to start")

	start := time.Now()
	cancel()
	err := waitRun(t, runErr)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want error wrapping DeadlineExceeded", err)
	}
	if elapsed < shutdownTimeout || elapsed >= shutdownTimeout*3/2 {
		t.Errorf("Run took %v after cancel, want in [%v, %v)", elapsed, shutdownTimeout, shutdownTimeout*3/2)
	}
	recv(t, reqDone, "in-flight client to fail after forced close")
}

// TestRunClosesConnGoingIdleDuringDrain guards the ConnState hook's close: a
// keep-alive request in flight at cancel finishes while a stalled
// partial-header connection still holds the drain. Its connection must close
// then, not stay open for new requests until the drain ends.
func TestRunClosesConnGoingIdleDuringDrain(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "ok")
	})

	rec := newRecorder()
	addr, cancel, runErr := startRun(t, h, Options{
		ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second,
		ShutdownTimeout: 5 * time.Second, hooks: rec.hooks(),
	})

	stalled := dial(t, addr)
	write(t, stalled, partialHeaders)
	recv(t, rec.firstRead, "server to read the stalled partial headers")

	keepAlive := dial(t, addr)
	write(t, keepAlive, partialHeaders+"\r\n")
	recv(t, started, "slow handler to start")

	cancel()
	recv(t, rec.drainReady, "drain step 4")
	once.Do(func() { close(release) })

	br := bufio.NewReader(keepAlive)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Close {
		t.Fatalf("status = %d, Close = %v; want 200 without Connection: close (started before the drain)", resp.StatusCode, resp.Close)
	}

	if err := keepAlive.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := br.Read(make([]byte, 1)); n != 0 || (err != io.EOF && !errors.Is(err, syscall.ECONNRESET)) {
		t.Fatalf("keep-alive conn after response: read n=%d err=%v, want closed (EOF or reset) within 1s", n, err)
	}
	select {
	case err := <-runErr:
		t.Fatalf("Run returned (%v) before the stalled connection ended; the test proves nothing", err)
	default:
	}

	// Release the drain: the stalled client gives up.
	stalled.Close()
	if err := waitRun(t, runErr); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
}
