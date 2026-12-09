package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/backend"
	"github.com/mikefodor/LoadBalancer/internal/balancer"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "synthetic timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

func TestErrorHandlerMapping(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name    string
		ctx     context.Context
		err     error
		want    int
		written bool
	}{
		{"dial refused", context.Background(), &net.OpError{Op: "dial", Err: errors.New("connection refused")}, 502, true},
		{"dial timeout", context.Background(), &net.OpError{Op: "dial", Err: timeoutErr{}}, 502, true},
		{"net timeout", context.Background(), timeoutErr{}, 504, true},
		{"deadline exceeded", context.Background(), context.DeadlineExceeded, 504, true},
		{"other", context.Background(), errors.New("boom"), 502, true},
		{"read timeout is not a dial error", context.Background(), &net.OpError{Op: "read", Err: timeoutErr{}}, 504, true},
		{"wrapped dial error", context.Background(), fmt.Errorf("x: %w", &net.OpError{Op: "dial", Err: timeoutErr{}}), 502, true},
		{"client gone", canceled, errors.New("context canceled"), 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := New(backend.NewPool(), &balancer.RoundRobin{}, Options{Logger: discardLogger()})
			b := healthyBackend(t, "http://127.0.0.1:1")
			req := httptest.NewRequest("GET", "http://x/", nil).WithContext(tc.ctx)
			rec := httptest.NewRecorder()
			h.errorHandler(b, rec, req, tc.err)
			if !tc.written {
				if rec.Code != http.StatusOK || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
					t.Fatalf("wrote something: code=%d header=%v body=%q", rec.Code, rec.Header(), rec.Body.String())
				}
				return
			}
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// front serves h on a real server and returns its URL.
func front(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func status(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestFailureAfter103Is502(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		// No Flush: 1xx is written immediately, and Flush would send a 200.
		panic(http.ErrAbortHandler) // drop the connection before the final response
	}))
	t.Cleanup(be.Close)
	h := New(backend.NewPool(healthyBackend(t, be.URL)), &balancer.RoundRobin{}, Options{Logger: discardLogger()})
	// Trace the client side to prove the 103 really reached it first.
	var got103 atomic.Bool
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		if code == 103 {
			got103.Store(true)
		}
		return nil
	}}
	req, _ := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), "GET", front(t, h), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if !got103.Load() {
		t.Fatal("client never saw the 103")
	}
}

func TestUnaskedUpgrade101Is502(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				http.ReadRequest(bufio.NewReader(c))
				io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			}()
		}
	}()
	h := New(backend.NewPool(healthyBackend(t, "http://"+ln.Addr().String())), &balancer.RoundRobin{}, Options{Logger: discardLogger()})
	if got := status(t, front(t, h)); got != 502 {
		t.Fatalf("status = %d, want 502", got)
	}
}

func TestInjectedDialErrorIs502AndNoSecondBackend(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}},
		{"timeout", &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dials atomic.Int64
			opts := Options{Logger: discardLogger(), DialContext: func(context.Context, string, string) (net.Conn, error) {
				dials.Add(1)
				return nil, tc.err
			}}
			b1 := healthyBackend(t, "http://10.255.0.1:9000")
			b2 := healthyBackend(t, "http://10.255.0.2:9000")
			bal := newCounting()
			h := New(backend.NewPool(b1, b2), bal, opts)
			if rec := get(h, "http://x/", nil); rec.Code != 502 {
				t.Fatalf("status = %d, want 502", rec.Code)
			}
			if n := dials.Load(); n != 1 {
				t.Fatalf("dials = %d, want 1 (second backend must not be contacted)", n)
			}
			if n := bal.picks.Load(); n != 1 {
				t.Fatalf("picks = %d, want 1", n)
			}
		})
	}
}

func TestClosedBackendIs502(t *testing.T) {
	be := httptest.NewServer(http.NotFoundHandler())
	u := be.URL
	be.Close()
	h := New(backend.NewPool(healthyBackend(t, u)), &balancer.RoundRobin{}, Options{Logger: discardLogger()})
	if got := status(t, front(t, h)); got != 502 {
		t.Fatalf("status = %d, want 502", got)
	}
}

func TestResponseHeaderTimeoutIs504(t *testing.T) {
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // lets be.Close return
	}))
	t.Cleanup(be.Close)
	h := New(backend.NewPool(healthyBackend(t, be.URL)), &balancer.RoundRobin{},
		Options{Logger: discardLogger(), ResponseHeaderTimeout: 50 * time.Millisecond})
	if got := status(t, front(t, h)); got != 504 {
		t.Fatalf("status = %d, want 504", got)
	}
}

func TestCanceledClientGetsNothingWritten(t *testing.T) {
	started := make(chan struct{})
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(be.Close)
	h := New(backend.NewPool(healthyBackend(t, be.URL)), &balancer.RoundRobin{}, Options{Logger: discardLogger()})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest("GET", "http://x/", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { h.ServeHTTP(rec, req); close(done) }()
	select {
	case <-started:
	case <-time.After(wait):
		t.Fatal("backend never saw the request")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("ServeHTTP did not return after cancel")
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Fatalf("wrote something: code=%d header=%v body=%q", rec.Code, rec.Header(), rec.Body.String())
	}
}

// hijackRecorder wraps a ResponseWriter and records Hijack calls.
type hijackRecorder struct {
	http.ResponseWriter
	hijacked atomic.Bool
}

func (hr *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hr.hijacked.Store(true)
	return hr.ResponseWriter.(http.Hijacker).Hijack()
}

func TestUpgradeHeaderDroppedAndNotHijacked(t *testing.T) {
	// The backend answers 101 to everything. Without the Upgrade deletion,
	// ReverseProxy would see a matching upgrade and hijack the connection.
	seen := make(chan http.Header, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				seen <- req.Header.Clone()
				io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			}()
		}
	}()
	h := New(backend.NewPool(healthyBackend(t, "http://"+ln.Addr().String())), &balancer.RoundRobin{}, Options{Logger: discardLogger()})

	hr := make(chan *hijackRecorder, 1)
	callerHdr := make(chan http.Header, 1)
	fe := front(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &hijackRecorder{ResponseWriter: w}
		h.ServeHTTP(rec, r)
		hr <- rec
		callerHdr <- r.Header.Clone()
	}))
	req, _ := http.NewRequest("GET", fe, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	select {
	case got := <-seen:
		if v := got.Get("Upgrade"); v != "" {
			t.Fatalf("backend saw Upgrade: %q", v)
		}
	case <-time.After(wait):
		t.Fatal("backend never saw the request")
	}
	select {
	case rec := <-hr:
		if rec.hijacked.Load() {
			t.Fatal("connection was hijacked")
		}
	case <-time.After(wait):
		t.Fatal("handler did not return")
	}
	select {
	case hdr := <-callerHdr:
		if v := hdr.Get("Upgrade"); v != "websocket" {
			t.Fatalf("caller's request header was modified: Upgrade = %q", v)
		}
	case <-time.After(wait):
		t.Fatal("handler did not return")
	}
}
