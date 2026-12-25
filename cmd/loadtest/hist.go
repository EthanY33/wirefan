package main

import (
	"math/bits"
	"sync/atomic"
)

// latencyHist counts latencies in buckets, so it can take every sample of a run
// of any length in 57 KiB. Below 256 ns each value has its own bucket. Above
// that, every power of two is split into 128, which keeps a bucket under 0.8%
// as wide as the values in it.
//
// All conns share one. A copy per conn would take about 290 MB at 5,000 conns,
// and every event already updates a shared counter (counters.recv).
type latencyHist struct {
	buckets [57 * 128]atomic.Int64
	max     atomic.Int64
}

// bucketOf returns the bucket for a latency, which must not be negative.
func bucketOf(ns int64) int {
	shift := max(bits.Len64(uint64(ns))-8, 0)
	return shift<<7 + int(ns>>shift)
}

// upperEdge returns the largest latency that belongs in bucket i.
func upperEdge(i int) int64 {
	shift := max(i>>7-1, 0)
	return int64(i-shift<<7)<<shift | (1<<shift - 1)
}

// record counts one latency. A negative one means the wall clock stepped back
// between the publish and the read, and counts as 0.
func (h *latencyHist) record(ns int64) {
	ns = max(ns, 0)
	h.buckets[bucketOf(ns)].Add(1)
	for {
		old := h.max.Load()
		if ns <= old || h.max.CompareAndSwap(old, ns) {
			return
		}
	}
}

func (h *latencyHist) count() int64 {
	var n int64
	for i := range h.buckets {
		n += h.buckets[i].Load()
	}
	return n
}

// quantile returns the latency at quantile q, or 0 when nothing was recorded.
// It reads the upper edge of the bucket, so the result can be up to 0.8% too
// high and is never too low.
func (h *latencyHist) quantile(q float64) int64 {
	n := h.count()
	rank := min(int64(q*float64(n)+0.5), n-1)
	for i := range h.buckets {
		if rank -= h.buckets[i].Load(); rank < 0 {
			return min(upperEdge(i), h.max.Load())
		}
	}
	return h.max.Load()
}
