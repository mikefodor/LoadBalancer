package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikefodor/LoadBalancer/internal/backend"
	"github.com/mikefodor/LoadBalancer/internal/balancer"
)

const wait = 5 * time.Second

type snapshot struct {
	host, path, query, xff, xfh string
}

// fakeBackend replies 200 with its name and reports each request it sees.
func fakeBackend(t *testing.T, name string) (*backend.Backend, <-chan snapshot) {
	t.Helper()
	ch := make(chan snapshot, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch <- snapshot{r.Host, r.URL.Path, r.URL.RawQuery,
			r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Forwarded-Host")}
		io.WriteString(w, name)
	}))
	t.Cleanup(srv.Close)
	return healthyBackend(t, srv.URL), ch
}

func healthyBackend(t *testing.T, raw string) *backend.Backend {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	b := backend.New(u)
	b.SetHealthy(true)
	return b
}

// countingBalancer wraps a Balancer and counts Pick and done calls.
type countingBalancer struct {
	inner  balancer.Balancer
	picks  atomic.Int64
	dones  atomic.Int64
	doneCh chan struct{}
}

func newCounting() *countingBalancer {
	return &countingBalancer{inner: &balancer.RoundRobin{}, doneCh: make(chan struct{}, 100)}
}

func (c *countingBalancer) Pick(cands []*backend.Backend) (*backend.Backend, func()) {
	c.picks.Add(1)
	b, done := c.inner.Pick(cands)
	return b, func() {
		done()
		c.dones.Add(1)
		c.doneCh <- struct{}{}
	}
}

func (c *countingBalancer) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-c.doneCh:
	case <-time.After(wait):
		t.Fatal("timed out waiting for done()")
	}
}

func get(h http.Handler, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	req.RemoteAddr = "9.9.9.9:4000"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func recv(t *testing.T, ch <-chan snapshot) snapshot {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(wait):
		t.Fatal("timed out waiting for backend request")
		return snapshot{}
	}
}

func TestForwarding(t *testing.T) {
	b, ch := fakeBackend(t, "a")
	h := New(backend.NewPool(b), &balancer.RoundRobin{}, Options{})

	rec := get(h, "http://orig.example/a/b?x=1&y=2", map[string]string{"X-Forwarded-For": "1.2.3.4"})
	if rec.Code != 200 || rec.Body.String() != "a" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	s := recv(t, ch)
	if s.xff != "1.2.3.4, 9.9.9.9" {
		t.Errorf("X-Forwarded-For = %q", s.xff)
	}
	if s.xfh != "orig.example" {
		t.Errorf("X-Forwarded-Host = %q", s.xfh)
	}
	if s.host != b.URL.Host {
		t.Errorf("Host = %q; want %q", s.host, b.URL.Host)
	}
	if s.path != "/a/b" || s.query != "x=1&y=2" {
		t.Errorf("path/query = %q %q", s.path, s.query)
	}
}

func TestRoundRobinAndDoneOncePerRequest(t *testing.T) {
	a, _ := fakeBackend(t, "a")
	b, _ := fakeBackend(t, "b")
	cb := newCounting()
	h := New(backend.NewPool(a, b), cb, Options{})

	var got []string
	for range 6 {
		got = append(got, get(h, "http://x/", nil).Body.String())
	}
	want := []string{"a", "b", "a", "b", "a", "b"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("bodies = %v; want %v", got, want)
		}
	}
	if cb.picks.Load() != 6 || cb.dones.Load() != 6 {
		t.Fatalf("picks=%d dones=%d; want 6 and 6", cb.picks.Load(), cb.dones.Load())
	}
}

func TestDoneRunsOnceWhenBackendDiesMidResponse(t *testing.T) {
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
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
					return
				}
				// Promise 1000 bytes, send 5, then close.
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\nhello")
			}()
		}
	}()

	cb := newCounting()
	h := New(backend.NewPool(healthyBackend(t, "http://"+ln.Addr().String())), cb, Options{})
	// Record what the handler panics with, then re-panic so http.Server
	// still aborts the response.
	panicked := make(chan any, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				panicked <- v
				panic(v)
			}
		}()
		h.ServeHTTP(w, r)
	}))
	defer front.Close() // safety net; closed explicitly below

	resp, err := http.Get(front.URL)
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if err == nil {
		t.Fatal("client read succeeded; want a truncated-response error")
	}
	select {
	case v := <-panicked:
		if v != http.ErrAbortHandler {
			t.Fatalf("handler panicked with %v; want http.ErrAbortHandler", v)
		}
	case <-time.After(wait):
		t.Fatal("handler did not panic")
	}
	// Close blocks until handlers have returned, so a second done() would
	// have happened by now.
	front.Close()
	if n := cb.dones.Load(); n != 1 {
		t.Fatalf("done ran %d times; want 1", n)
	}
}

func TestNoHealthyBackendsIs503(t *testing.T) {
	down, _ := fakeBackend(t, "a")
	down.SetHealthy(false)
	tests := []struct {
		name string
		pool *backend.Pool
	}{
		{"all unhealthy", backend.NewPool(down)},
		{"empty pool", backend.NewPool()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cb := newCounting()
			h := New(tt.pool, cb, Options{})
			if rec := get(h, "http://x/", nil); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d; want 503", rec.Code)
			}
			if cb.picks.Load() != 0 {
				t.Fatalf("Pick called %d times; want 0", cb.picks.Load())
			}
		})
	}
}

func TestTransportFields(t *testing.T) {
	opts := Options{DialTimeout: time.Second, ResponseHeaderTimeout: 3 * time.Second, BackendIdleTimeout: 4 * time.Second}
	h := New(backend.NewPool(), &balancer.RoundRobin{}, opts)
	tr := h.transport
	if h.dialer == nil || h.dialer.Timeout != opts.DialTimeout || h.dialer.KeepAlive != 30*time.Second {
		t.Errorf("dialer = %+v; want Timeout %v and KeepAlive 30s", h.dialer, opts.DialTimeout)
	}
	checks := []struct {
		name string
		ok   bool
	}{
		{"Proxy nil", tr.Proxy == nil},
		{"DialContext set", tr.DialContext != nil},
		{"MaxIdleConnsPerHost 64", tr.MaxIdleConnsPerHost == 64},
		{"MaxIdleConns 0", tr.MaxIdleConns == 0},
		{"IdleConnTimeout", tr.IdleConnTimeout == 4*time.Second},
		{"ResponseHeaderTimeout", tr.ResponseHeaderTimeout == 3*time.Second},
		{"ExpectContinueTimeout 1s", tr.ExpectContinueTimeout == time.Second},
		{"DisableCompression", tr.DisableCompression},
		{"ForceAttemptHTTP2 false", !tr.ForceAttemptHTTP2},
	}
	for _, c := range checks {
		if !c.ok {
			t.Errorf("transport field wrong: %s", c.name)
		}
	}
}

func TestDialContextOverride(t *testing.T) {
	called := make(chan string, 1)
	opts := Options{DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		select {
		case called <- addr:
		default:
		}
		return nil, errors.New("synthetic dial failure")
	}}
	b := healthyBackend(t, "http://10.255.0.1:9000")
	h := New(backend.NewPool(b), &balancer.RoundRobin{}, opts)

	get(h, "http://x/", nil)
	select {
	case addr := <-called:
		if addr != "10.255.0.1:9000" {
			t.Fatalf("dialed %q", addr)
		}
	case <-time.After(wait):
		t.Fatal("injected dialer was not used")
	}
}
