package limiter

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock safe for concurrent use.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	return c
}

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

func TestTokenBucketBurstThenReject(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(10, time.Second, clk.Now)
	for i := 0; i < 10; i++ {
		d := b.Take()
		if !d.Allowed {
			t.Fatalf("request %d rejected inside the burst", i)
		}
		if d.Remaining != 9-i {
			t.Errorf("request %d: remaining = %d, want %d", i, d.Remaining, 9-i)
		}
		if d.Limit != 10 {
			t.Errorf("limit = %d", d.Limit)
		}
	}
	d := b.Take()
	if d.Allowed {
		t.Fatal("11th request admitted")
	}
	if d.RetryAfter != 100*time.Millisecond {
		t.Errorf("retry after = %v, want 100ms", d.RetryAfter)
	}
	if d.Reset != time.Second {
		t.Errorf("reset = %v, want 1s", d.Reset)
	}
}

func TestTokenBucketRefill(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(10, time.Second, clk.Now)
	for i := 0; i < 10; i++ {
		b.Take()
	}
	clk.Advance(99 * time.Millisecond)
	if b.Take().Allowed {
		t.Fatal("admitted before a token was refilled")
	}
	clk.Advance(time.Millisecond)
	if !b.Take().Allowed {
		t.Fatal("rejected after one refill interval")
	}
	if b.Take().Allowed {
		t.Fatal("one interval refilled more than one token")
	}
	clk.Advance(time.Hour)
	n := 0
	for b.Take().Allowed {
		n++
	}
	if n != 10 {
		t.Errorf("after a long idle period the burst is %d, want 10 (capacity)", n)
	}
}

// A window that does not divide evenly by the limit must still give the full
// burst and must never refill faster than limit per window.
func TestTokenBucketUnevenInterval(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(3, time.Second, clk.Now)
	n := 0
	for b.Take().Allowed {
		n++
	}
	if n != 3 {
		t.Fatalf("burst = %d, want 3", n)
	}
	clk.Advance(time.Second)
	n = 0
	for b.Take().Allowed {
		n++
	}
	if n > 3 {
		t.Fatalf("refilled %d tokens in one window, want at most 3", n)
	}
}

func TestTokenBucketConcurrentExact(t *testing.T) {
	clk := newFakeClock() // frozen: no refill during the test
	b := NewTokenBucket(1000, time.Minute, clk.Now)
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				if b.Take().Allowed {
					admitted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != 1000 {
		t.Fatalf("admitted %d of 8000 concurrent requests, want exactly 1000", got)
	}
}

// arrivals generates a seeded random arrival pattern over horizon: a mix of
// Poisson traffic, tight bursts and idle gaps, so that the bucket is seen
// empty, full and in between.
func arrivals(rng *rand.Rand, horizon time.Duration, meanGap time.Duration) []time.Duration {
	var out []time.Duration
	var t time.Duration
	for t < horizon {
		switch rng.IntN(10) {
		case 0: // burst
			n := 1 + rng.IntN(200)
			for i := 0; i < n; i++ {
				out = append(out, t)
				t += time.Duration(rng.Int64N(int64(time.Millisecond)))
			}
		case 1: // idle gap
			t += time.Duration(rng.Int64N(int64(20 * meanGap)))
		default:
			t += time.Duration(rng.ExpFloat64() * float64(meanGap))
			out = append(out, t)
		}
	}
	return out
}

// maxInAnyWindow returns the largest number of timestamps (sorted) that fall
// in any half-open interval [t, t+w).
func maxInAnyWindow(ts []time.Duration, w time.Duration) int {
	best, j := 0, 0
	for i := range ts {
		for ts[i]-ts[j] >= w {
			j++
		}
		best = max(best, i-j+1)
	}
	return best
}

// Property: under any arrival pattern a token bucket never admits more than
// limit + burst (burst = limit) in any interval of one window, and in the long
// run never more than burst + elapsed/window * limit.
func TestTokenBucketPropertyNeverOverAdmits(t *testing.T) {
	for seed := uint64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed*7919))
		limit := 1 + rng.IntN(300)
		window := time.Duration(1+rng.IntN(2000)) * time.Millisecond
		meanGap := window / time.Duration(limit) / time.Duration(1+rng.IntN(8)) // up to 8x overload
		meanGap = max(meanGap, time.Microsecond)
		horizon := 20 * window
		t.Run(fmt.Sprintf("seed%d_limit%d_window%v", seed, limit, window), func(t *testing.T) {
			clk := newFakeClock()
			start := clk.Now()
			b := NewTokenBucket(limit, window, clk.Now)
			var admitted []time.Duration
			for _, at := range arrivals(rng, horizon, meanGap) {
				clk.ns.Store(start.Add(at).UnixNano())
				if b.Take().Allowed {
					admitted = append(admitted, at)
				}
			}
			if !sort.SliceIsSorted(admitted, func(i, j int) bool { return admitted[i] < admitted[j] }) {
				t.Fatal("arrivals not sorted")
			}
			if got := maxInAnyWindow(admitted, window); got > 2*limit {
				t.Fatalf("admitted %d in one window, want <= limit+burst = %d", got, 2*limit)
			}
			if len(admitted) > 0 {
				elapsed := admitted[len(admitted)-1]
				bound := limit + int(int64(elapsed)*int64(limit)/int64(window)) + 1
				if len(admitted) > bound {
					t.Fatalf("admitted %d over %v, want <= %d", len(admitted), elapsed, bound)
				}
			}
		})
	}
}

// Under steady overload the bucket must also not under-admit: the long-run
// rate converges to limit per window.
func TestTokenBucketSteadyOverloadRate(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(100, time.Second, clk.Now)
	admitted := 0
	const step = time.Second / 400 // 4x the limit
	for i := 0; i < 400*30; i++ {
		if b.Take().Allowed {
			admitted++
		}
		clk.Advance(step)
	}
	// 30 s at 100/s plus the initial burst of 100.
	if admitted < 3000 || admitted > 3100 {
		t.Fatalf("admitted %d in 30s, want 3000..3100", admitted)
	}
}

func TestKeyedTokenBucketIndependentKeys(t *testing.T) {
	clk := newFakeClock()
	k := NewKeyedTokenBucket(2, time.Second, 0, clk.Now)
	ctx := context.Background()
	for _, key := range []string{"a", "b"} {
		for i := 0; i < 2; i++ {
			if d, _ := k.Allow(ctx, key); !d.Allowed {
				t.Fatalf("key %s request %d rejected", key, i)
			}
		}
		if d, _ := k.Allow(ctx, key); d.Allowed {
			t.Fatalf("key %s over-admitted", key)
		}
	}
	if k.Len() != 2 {
		t.Fatalf("len = %d", k.Len())
	}
}

func TestKeyedTokenBucketBoundedKeysLRU(t *testing.T) {
	clk := newFakeClock()
	// One key per shard at most: maxKeys = number of shards.
	k := NewKeyedTokenBucket(1, time.Hour, keyShards, clk.Now)
	ctx := context.Background()
	for i := 0; i < 10*keyShards; i++ {
		if d, _ := k.Allow(ctx, fmt.Sprint("flood", i)); !d.Allowed {
			t.Fatalf("new key %d rejected: unseen keys must get their own bucket", i)
		}
	}
	if n := k.Len(); n > keyShards {
		t.Fatalf("tracking %d keys, cap %d", n, keyShards)
	}
	// A key used again right away is still tracked (most recently used) and
	// stays limited.
	if d, _ := k.Allow(ctx, "victim"); !d.Allowed {
		t.Fatal("first request of a new key rejected")
	}
	if d, _ := k.Allow(ctx, "victim"); d.Allowed {
		t.Fatal("most recently used key was evicted")
	}
}

func TestKeyedTokenBucketLongKeysBounded(t *testing.T) {
	k := NewKeyedTokenBucket(1, time.Hour, 0, nil)
	long := strings.Repeat("x", 1<<20)
	for i := 0; i < 4; i++ {
		k.Allow(context.Background(), long+fmt.Sprint(i)) //nolint:errcheck // never fails
	}
	for i := range k.shards {
		for key := range k.shards[i].items {
			if len(key) > 2+maxRawKey {
				t.Fatalf("stored a %d-byte key", len(key))
			}
		}
	}
	if d, _ := k.Allow(context.Background(), long+"0"); d.Allowed {
		t.Fatal("hashed key lost its bucket")
	}
}

func TestNormalizeKey(t *testing.T) {
	long := strings.Repeat("k", 100)
	h := NormalizeKey(long)
	if !strings.HasPrefix(h, "s:") || len(h) != 2+32 {
		t.Fatalf("hashed form %q", h)
	}
	if NormalizeKey(long) != h {
		t.Fatal("not stable")
	}
	// A raw key equal to the digest text never equals the digest form.
	if NormalizeKey(h[2:]) == h || NormalizeKey(h) == h {
		t.Fatal("raw and hashed key spaces collide")
	}
	if NormalizeKey("a") == NormalizeKey("b") || NormalizeKey("a") != "r:a" {
		t.Fatal("short keys")
	}
}

func TestKeyedTokenBucketConcurrent(t *testing.T) {
	clk := newFakeClock()
	k := NewKeyedTokenBucket(50, time.Minute, 0, clk.Now)
	var admitted [4]atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := g % 4
				if d, _ := k.Allow(context.Background(), fmt.Sprint(key)); d.Allowed {
					admitted[key].Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	for i := range admitted {
		if got := admitted[i].Load(); got != 50 {
			t.Errorf("key %d admitted %d, want 50", i, got)
		}
	}
}

func BenchmarkTokenBucketParallel(b *testing.B) {
	tb := NewTokenBucket(1<<30, time.Second, nil)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tb.Take()
		}
	})
}
