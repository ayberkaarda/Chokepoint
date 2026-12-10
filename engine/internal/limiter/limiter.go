// Package limiter decides whether a request may proceed under a rate limit.
//
// Two algorithms are provided: TokenBucket, a lock-free local bucket kept in
// the proxy's memory, and SlidingWindowCounter, a weighted sliding-window
// counter kept in Redis so that several proxy replicas share one limit.
package limiter

import (
	"context"
	"time"
)

// Decision is the outcome of one admission check.
type Decision struct {
	// Allowed reports whether the request may proceed.
	Allowed bool
	// Limit is the configured number of requests per window.
	Limit int
	// Remaining is an estimate of how many more requests the current window
	// admits after this one (0 when rejected).
	Remaining int
	// RetryAfter is how long a rejected caller should wait before the next
	// request can be admitted; zero when allowed.
	RetryAfter time.Duration
	// Reset is how long until the limit is fully replenished: the end of the
	// current window for the sliding window, a full bucket for the token
	// bucket.
	Reset time.Duration
}

// Limiter admits or rejects requests counted per key.
type Limiter interface {
	// Allow takes one unit for key. A non-nil error means the shared backend
	// could not decide; the returned Decision then comes from a local
	// fallback (see SlidingWindowCounter) and is still to be enforced.
	Allow(ctx context.Context, key string) (Decision, error)
}

// Clock returns the current time; tests inject a fake one.
type Clock func() time.Time
