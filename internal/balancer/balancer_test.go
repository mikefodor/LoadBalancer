package balancer

import (
	"fmt"
	"net/url"
	"sync"
	"testing"

	"github.com/mikefodor/LoadBalancer/internal/backend"
)

func backends(t *testing.T, n int) []*backend.Backend {
	t.Helper()
	bs := make([]*backend.Backend, n)
	for i := range bs {
		u, err := url.Parse(fmt.Sprintf("http://10.0.0.%d:9000", i+1))
		if err != nil {
			t.Fatal(err)
		}
		bs[i] = backend.New(u)
	}
	return bs
}

func TestRoundRobinRotationOrder(t *testing.T) {
	tests := []struct {
		name  string
		n     int   // number of candidates
		picks int   // number of Pick calls
		want  []int // expected candidate index per pick
	}{
		{"one candidate", 1, 4, []int{0, 0, 0, 0}},
		{"two candidates", 2, 5, []int{0, 1, 0, 1, 0}},
		{"three candidates", 3, 7, []int{0, 1, 2, 0, 1, 2, 0}},
		{"four candidates, two cycles", 4, 8, []int{0, 1, 2, 3, 0, 1, 2, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bs := backends(t, tt.n)
			var rr RoundRobin
			for i := range tt.picks {
				got, done := rr.Pick(bs)
				done()
				if want := bs[tt.want[i]]; got != want {
					t.Fatalf("pick %d = %s; want %s", i, got.URL, want.URL)
				}
			}
		})
	}
}

// TestRoundRobinCandidatesChange pins the §3 trade-off: the counter is shared
// across picks, so when the candidate list changes the rotation continues from
// the counter, not from the start of the new list.
func TestRoundRobinCandidatesChange(t *testing.T) {
	bs := backends(t, 3)
	var rr RoundRobin
	steps := []struct {
		candidates []*backend.Backend
		want       *backend.Backend
	}{
		{bs, bs[0]},     // n=0
		{bs, bs[1]},     // n=1
		{bs[:2], bs[0]}, // n=2, 2%2=0
		{bs[:2], bs[1]}, // n=3, 3%2=1
		{bs, bs[1]},     // n=4, 4%3=1
		{bs[2:], bs[2]}, // n=5, only one candidate
		{bs, bs[0]},     // n=6, 6%3=0
	}
	for i, s := range steps {
		got, done := rr.Pick(s.candidates)
		done()
		if got != s.want {
			t.Fatalf("step %d: got %s; want %s", i, got.URL, s.want.URL)
		}
	}
}

func TestRoundRobinConcurrentEvenDistribution(t *testing.T) {
	const (
		numBackends   = 5
		numGoroutines = 16
		picksEach     = 1001 // 16016 picks over 5 backends leaves a remainder, so counts differ by 1
	)
	bs := backends(t, numBackends)
	var rr RoundRobin

	start := make(chan struct{})
	results := make([]map[*backend.Backend]int, numGoroutines)
	var wg sync.WaitGroup
	for g := range numGoroutines {
		wg.Go(func() {
			counts := make(map[*backend.Backend]int, numBackends)
			<-start
			for range picksEach {
				b, done := rr.Pick(bs)
				counts[b]++
				done()
			}
			results[g] = counts
		})
	}
	close(start)
	wg.Wait()

	total := make(map[*backend.Backend]int, numBackends)
	for _, counts := range results {
		for b, c := range counts {
			total[b] += c
		}
	}
	minC, maxC, sum := int(^uint(0)>>1), 0, 0
	for _, b := range bs {
		c := total[b]
		sum += c
		minC, maxC = min(minC, c), max(maxC, c)
	}
	if sum != numGoroutines*picksEach {
		t.Fatalf("total picks = %d; want %d", sum, numGoroutines*picksEach)
	}
	if maxC-minC > 1 {
		t.Fatalf("uneven distribution: min %d, max %d (want max-min <= 1); counts %v", minC, maxC, total)
	}
	t.Logf("per-backend picks: min %d, max %d", minC, maxC)
}

func TestRoundRobinDoneIsSafe(t *testing.T) {
	bs := backends(t, 2)
	var rr RoundRobin

	_, done := rr.Pick(bs)
	if done == nil {
		t.Fatal("done is nil")
	}
	done()

	// done from many picks, called concurrently, must not race or panic.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 32 {
		_, d := rr.Pick(bs)
		wg.Go(func() {
			<-start
			d()
		})
	}
	close(start)
	wg.Wait()
}
