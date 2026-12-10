package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const waitTimeout = 5 * time.Second

// syncBuffer is a log destination safe to read while run writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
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

// start runs demo-backend named name on 127.0.0.1:0 and returns its address,
// a cancel func and run's result.
func start(t *testing.T, name string, logw io.Writer) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan net.Addr, 1)
	errc := make(chan error, 1)
	go func() {
		errc <- run(ctx, []string{"-addr", "127.0.0.1:0", "-name", name}, logw, func(a net.Addr) { addrs <- a })
	}()
	t.Cleanup(cancel)
	select {
	case a := <-addrs:
		return a.String(), cancel, errc
	case err := <-errc:
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitTimeout):
		t.Fatal("onListening was not called")
	}
	return "", nil, nil
}

func TestAnswersWithName(t *testing.T) {
	t.Parallel()
	var logs syncBuffer
	addr, _, _ := start(t, "alpha", &logs)

	for _, path := range []string{"/", "/healthz", "/any/path?q=1"} {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "alpha\n" {
			t.Errorf("GET %s = %d %q, want 200 %q", path, resp.StatusCode, body, "alpha\n")
		}
	}
	if !strings.Contains(logs.String(), "GET /any/path?q=1") {
		t.Errorf("request not logged; logs:\n%s", logs.String())
	}
}

func TestShutsDownOnCancel(t *testing.T) {
	t.Parallel()
	addr, cancel, errc := start(t, "beta", io.Discard)

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("run = %v, want nil", err)
		}
	case <-time.After(waitTimeout):
		t.Fatal("run did not return after cancel")
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		c.Close()
		t.Fatal("still accepting connections after run returned")
	}
}
