// Package loadgen drives HTTP load at a target and reports what happened,
// second by second.
//
// # Models
//
// A scenario is a list of stages run one after the other. An open stage
// sends at a rate (constant, a linear ramp, or steps) whatever the target
// does: each send has an intended time fixed in advance, and its latency is
// measured from that intended time, not from the moment it actually left.
// When the target slows down, sends that could not leave on time wait in a
// bounded queue for one of at most max_in_flight workers, and the wait is
// part of their latency; this is the correction for coordinated omission
// (see docs/adr/0006-coordinated-omission.md). Sends that find the queue
// full are counted as missed, never silently dropped. The time from the
// actual send is recorded as well, as service time. A closed stage runs a
// number of workers (constant, ramped or stepped) that each send, wait for
// the answer, optionally think, and send again; there latency and service
// time are the same thing.
//
// # Bounds
//
// Rates, concurrency, durations, timeouts and bodies are capped by Limits;
// one run is active at a time by default and the last few reports are kept
// in memory. A run without a target connects to this proxy's own data-plane
// address whatever its URL says; other targets must be on an operator
// allowlist. Redirects are never followed.
//
// # Report
//
// Series points, stage summaries and the run summary share these fields:
// offered (intended sends, or sends in a closed stage), sent, missed (queue
// full), late (sent more than LateAfter after the intended time), responses,
// codes by status class, errors (4xx, 5xx, timeout, connection), error_rate,
// and latency_ms / service_ms percentiles (p50, p90, p95, p99, max).
// Outcomes and latencies of a series point belong to the second the requests
// were scheduled in; its achieved_rps counts responses that finished during
// that wall-clock second. An SLO such as p99 <= 250 ms yields the first
// second (with its stage, step and offered rate) at which the percentile
// crossed the objective and stayed above it, and a verdict per stage.
// goodput_rps counts the answers of achieved_rps with a status below 400.
//
// # Breaking point
//
// Every report carries a breaking point: the knee of goodput over offered
// rate (the first second whose goodput, smoothed over 3 s, falls below 90 %
// of the offered rate shifted by the unloaded latency and stays there for
// 5 consecutive seconds, after at least 3 s that kept up) with a
// confidence, and with an SLO the highest offered rate held for sustain_s
// seconds within it. No knee is claimed on too little data (see
// docs/adr/0007-breaking-point-detection.md). The JSON shape is documented
// in docs/api.md.
package loadgen
