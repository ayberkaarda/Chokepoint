// Package stats is a per-route streaming statistics engine for the proxy.
//
// Every route owns a ring of one-second slots. Each slot holds a request
// count, a 5xx count, counts per status class, the exact maximum latency and a
// log-linear latency histogram. Raw samples are never stored: windows of up to
// the configured history (default five minutes) are answered by merging the
// per-second histograms on read. Windows and series are made of complete
// seconds: the current, still running second is left out until it ends, so a
// one-second snapshot always describes one full second.
//
// # Histogram
//
// Latencies are bucketed in nanoseconds with an HDR-style log-linear layout:
// values below 64ns get one bucket each, and every power of two above that is
// split into 32 equal sub-buckets. That gives 1024 buckets covering 0 to about
// 68.7s; larger values fall into the last bucket (Max stays exact). A
// percentile is reported as the midpoint of the bucket holding its rank, so
// the relative error against the exact sample percentile is at most 1/64
// (about 1.6%), and reported percentiles are never above the exact Max. A
// percentile whose rank falls in the last bucket (68.7s and above) is
// reported as Max, since that bucket has no usable midpoint.
//
// # Concurrency and cost
//
// Record is allocation-free once a route's slot for the current ring position
// exists, and takes no lock on the hot path: route lookup is a read of an
// immutable map behind an atomic pointer, and all counters are atomics. A
// slot is cleared under a per-slot mutex once per second per route, when the
// ring wraps onto it. Readers copy a slot and discard it if the slot was
// recycled during the copy. Memory is about 4.2KB per route per second of
// history that saw traffic, so roughly 1.3MB for a busy route with the
// default five-minute history. Forget drops a route and its memory.
//
// # Status codes
//
// Snapshot.Codes is keyed by status class: 1 to 5 for 1xx to 5xx, and 0 for
// anything outside 100..599 (for example a status the proxy never received).
// Errors counts 5xx responses only.
//
// # JSON shape
//
// Snapshot, Bucket and Point implement json.Marshaler. Durations are emitted
// as float milliseconds, and status classes as "1xx".."5xx" plus "other":
//
//	{
//	  "route": "orders",
//	  "window_s": 60,
//	  "count": 1200,
//	  "errors": 12,
//	  "rps": 20.1,
//	  "error_rate": 0.01,
//	  "p50_ms": 12.3,
//	  "p95_ms": 48.1,
//	  "p99_ms": 97.4,
//	  "max_ms": 210.6,
//	  "buckets": [{"le_ms": 1.024, "count": 3}, {"le_ms": 2.048, "count": 40}],
//	  "codes": {"2xx": 1188, "5xx": 12}
//	}
//
// Buckets lists only non-empty display buckets (at most 40), each with its
// exclusive upper bound. A Series point looks like:
//
//	{"time": "2026-01-02T15:04:05Z", "count": 20, "errors": 0, "p50_ms": 11.9, "p99_ms": 80.2}
package stats
