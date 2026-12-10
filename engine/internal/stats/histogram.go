package stats

import "time"

// Histogram is a standalone latency histogram with the same log-linear
// layout as the engine's per-second slots (relative error at most 1/64, an
// exact maximum, no raw samples). It is meant for callers that keep their own
// windows, such as the load generator. A Histogram is not safe for
// concurrent use; its zero value is empty and ready to use. It takes about
// 8 KiB.
type Histogram struct {
	total uint64
	max   int64
	hist  [numBuckets]uint64
}

// Record adds one latency. A negative latency counts as zero.
func (h *Histogram) Record(d time.Duration) {
	ns := max(int64(d), 0)
	h.hist[bucketIndex(ns)]++
	h.total++
	if ns > h.max {
		h.max = ns
	}
}

// Merge adds every sample of o to h.
func (h *Histogram) Merge(o *Histogram) {
	if o == nil || o.total == 0 {
		return
	}
	for i, c := range o.hist {
		h.hist[i] += c
	}
	h.total += o.total
	if o.max > h.max {
		h.max = o.max
	}
}

// Count returns the number of recorded samples.
func (h *Histogram) Count() uint64 { return h.total }

// Max returns the exact largest recorded latency.
func (h *Histogram) Max() time.Duration { return time.Duration(h.max) }

// Quantile returns the q-quantile (0 < q <= 1) as the midpoint of the bucket
// holding its rank, never above Max; zero when the histogram is empty.
func (h *Histogram) Quantile(q float64) time.Duration {
	return time.Duration(quantile(&h.hist, h.total, h.max, q))
}

// Reset empties the histogram.
func (h *Histogram) Reset() { *h = Histogram{} }
