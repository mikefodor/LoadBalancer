package backend

import (
	"net/url"
	"slices"
	"sync"
	"testing"
)

func mustBackend(t *testing.T, raw string) *Backend {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return New(u)
}

func threeBackends(t *testing.T) []*Backend {
	t.Helper()
	return []*Backend{
		mustBackend(t, "http://10.0.0.1:9000"),
		mustBackend(t, "http://10.0.0.2:9000"),
		mustBackend(t, "http://10.0.0.3:9000"),
	}
}

func TestNewStartsUnhealthy(t *testing.T) {
	b := mustBackend(t, "http://10.0.0.1:9000")
	if b.Healthy() {
		t.Fatal("new backend is healthy; want unhealthy until a probe passes")
	}
	if got := b.URL.String(); got != "http://10.0.0.1:9000" {
		t.Fatalf("URL = %q", got)
	}
	b.SetHealthy(true)
	if !b.Healthy() {
		t.Fatal("SetHealthy(true) did not take effect")
	}
	b.SetHealthy(false)
	if b.Healthy() {
		t.Fatal("SetHealthy(false) did not take effect")
	}
}

func TestPoolHealthy(t *testing.T) {
	tests := []struct {
		name    string
		healthy []bool // per backend, in pool order
		want    []int  // indexes of the expected healthy backends
	}{
		{"none healthy", []bool{false, false, false}, []int{}},
		{"some healthy", []bool{true, false, true}, []int{0, 2}},
		{"one healthy", []bool{false, true, false}, []int{1}},
		{"all healthy", []bool{true, true, true}, []int{0, 1, 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := threeBackends(t)
			for i, h := range tt.healthy {
				bs[i].SetHealthy(h)
			}
			p := NewPool(bs...)

			got := p.Healthy()
			if got == nil {
				t.Fatal("Healthy() = nil; want a non-nil slice")
			}
			want := make([]*Backend, 0, len(tt.want))
			for _, i := range tt.want {
				want = append(want, bs[i])
			}
			if !slices.Equal(got, want) {
				t.Fatalf("Healthy() = %v; want %v", urls(got), urls(want))
			}
		})
	}
}

func TestPoolHealthyFollowsFlagChanges(t *testing.T) {
	bs := threeBackends(t)
	p := NewPool(bs...)
	if n := len(p.Healthy()); n != 0 {
		t.Fatalf("len(Healthy()) = %d; want 0", n)
	}
	bs[1].SetHealthy(true)
	if got := p.Healthy(); !slices.Equal(got, []*Backend{bs[1]}) {
		t.Fatalf("Healthy() = %v; want [%s]", urls(got), bs[1].URL)
	}
}

func TestPoolAllReturnsEveryBackend(t *testing.T) {
	bs := threeBackends(t)
	bs[0].SetHealthy(true)
	p := NewPool(bs...)
	if got := p.All(); !slices.Equal(got, bs) {
		t.Fatalf("All() = %v; want %v", urls(got), urls(bs))
	}
}

func TestPoolIsImmutable(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(p *Pool, input []*Backend)
	}{
		{"modify Healthy result", func(p *Pool, _ []*Backend) {
			h := p.Healthy()
			h[0] = nil
			_ = append(h[:0], nil, nil, nil)
		}},
		{"modify All result", func(p *Pool, _ []*Backend) {
			a := p.All()
			a[0], a[2] = a[2], nil
		}},
		{"modify NewPool input", func(_ *Pool, input []*Backend) {
			input[0] = nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := threeBackends(t)
			for _, b := range bs {
				b.SetHealthy(true)
			}
			want := slices.Clone(bs)
			p := NewPool(bs...)

			tt.mutate(p, bs)

			if got := p.All(); !slices.Equal(got, want) {
				t.Fatalf("All() = %v; want %v", urls(got), urls(want))
			}
			if got := p.Healthy(); !slices.Equal(got, want) {
				t.Fatalf("Healthy() = %v; want %v", urls(got), urls(want))
			}
		})
	}
}

// TestPoolConcurrentReadWrite exercises the one shared mutable field under
// -race: a writer flips health flags while readers filter the pool.
func TestPoolConcurrentReadWrite(t *testing.T) {
	bs := threeBackends(t)
	p := NewPool(bs...)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for i := range 1000 {
			bs[i%len(bs)].SetHealthy(i%2 == 0)
		}
	})
	for range 4 {
		wg.Go(func() {
			<-start
			for range 1000 {
				if n := len(p.Healthy()); n > len(bs) {
					t.Errorf("len(Healthy()) = %d > %d", n, len(bs))
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func urls(bs []*Backend) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		if b == nil {
			out[i] = "<nil>"
			continue
		}
		out[i] = b.URL.String()
	}
	return out
}
