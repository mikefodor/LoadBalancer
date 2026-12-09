package server

import (
	"bytes"
	"context"
	"errors"
	"go/build"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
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
