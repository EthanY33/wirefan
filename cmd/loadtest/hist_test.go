package main

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

// Every latency has to land in exactly one bucket, so the last value of a
// bucket and the first of the next one are checked for all of them.
func TestHistogramBucketsHaveNoGaps(t *testing.T) {
	last := len(latencyHist{}.buckets) - 1
	for i := 0; i <= last; i++ {
		edge := upperEdge(i)
		if got := bucketOf(edge); got != i {
			t.Fatalf("bucket %d ends at %d ns, which goes into bucket %d", i, edge, got)
		}
		if i == last {
			if edge != math.MaxInt64 {
				t.Errorf("the last bucket ends at %d ns, want the largest int64", edge)
			}
		} else if got := bucketOf(edge + 1); got != i+1 {
			t.Fatalf("%d ns goes into bucket %d, want %d", edge+1, got, i+1)
		}
	}
}

func TestHistogramMatchesExactSort(t *testing.T) {
	const n = 1_000_000
	rng := rand.New(rand.NewPCG(1, 2))
	var h latencyHist
	exact := make([]int64, n)
	for i := range exact {
		// 1 us to 10 s, with every power of ten equally likely.
		exact[i] = int64(math.Pow(10, 3+7*rng.Float64()))
		h.record(exact[i])
	}
	slices.Sort(exact)

	if got := h.count(); got != n {
		t.Errorf("count() = %d, want %d", got, n)
	}
	if got, want := h.max.Load(), exact[n-1]; got != want {
		t.Errorf("max = %d, want %d", got, want)
	}
	for _, q := range []float64{0.50, 0.90, 0.99, 0.999, 1} {
		want := exact[min(int(q*n+0.5), n-1)]
		if got := h.quantile(q); got < want || got-want > want/128 {
			t.Errorf("quantile(%v) = %d, want %d or up to 1/128 more", q, got, want)
		}
	}
}

func TestHistogramCountsConcurrentSamples(t *testing.T) {
	var h latencyHist
	var wg sync.WaitGroup
	for g := range 64 {
		wg.Go(func() {
			for i := range 10_000 {
				h.record(int64(g*10_000 + i))
			}
		})
	}
	wg.Wait()
	if got := h.count(); got != 640_000 {
		t.Errorf("count() = %d, want 640000", got)
	}
	if got := h.max.Load(); got != 639_999 {
		t.Errorf("max = %d, want 639999", got)
	}
}

func TestHistogramEmptyAndNegative(t *testing.T) {
	var h latencyHist
	if got := h.quantile(0.99); got != 0 {
		t.Errorf("quantile of an empty histogram = %d, want 0", got)
	}
	h.record(-5)
	if h.count() != 1 || h.quantile(0.5) != 0 || h.max.Load() != 0 {
		t.Errorf("a negative latency gave count %d, p50 %d, max %d, want 1, 0, 0", h.count(), h.quantile(0.5), h.max.Load())
	}
}
