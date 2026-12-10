package limiter

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"
)

// TokenBucket is a local, lock-free token bucket: it holds up to limit tokens
// (the burst) and refills one token every window/limit.
//
// It is kept in the equivalent "theoretical arrival time" form (GCRA): a
// single atomic int64 records when the bucket would be full again, and Allow
// advances it with a compare-and-swap, so the hot path takes no lock and does
// no allocation. The refill interval is window/limit rounded up to whole
// nanoseconds, which can only make the bucket slightly stricter, never looser.
type TokenBucket struct {
	limit    int
	interval int64 // nanoseconds per token
	span     int64 // limit * interval: the time it takes to refill from empty
	epoch    time.Time
	now      Clock
	tat      atomic.Int64 // nanoseconds since epoch at which the bucket is full
}

// NewTokenBucket returns a full bucket of limit tokens that refills limit
// tokens per window. now may be nil for the wall clock.
func NewTokenBucket(limit int, window time.Duration, now Clock) *TokenBucket {
	if limit < 1 {
		limit = 1
	}
	if window < 1 {
		window = 1
	}
	if now == nil {
		now = time.Now
	}
	interval := (int64(window) + int64(limit) - 1) / int64(limit)
	return &TokenBucket{
		limit:    limit,
		interval: interval,
		span:     interval * int64(limit),
		epoch:    now(),
		now:      now,
	}
}

// Take takes one token now.
func (b *TokenBucket) Take() Decision {
	return b.takeAt(int64(b.now().Sub(b.epoch)))
}

// Allow implements Limiter; the key is ignored and the error is always nil.
func (b *TokenBucket) Allow(context.Context, string) (Decision, error) {
	return b.Take(), nil
}

func (b *TokenBucket) takeAt(now int64) Decision {
	for {
		tat := b.tat.Load()
		next := max(tat, now) + b.interval
		if next-now > b.span {
			return Decision{
				Limit:      b.limit,
				RetryAfter: time.Duration(next - now - b.span),
				Reset:      time.Duration(max(tat-now, 0)),
			}
		}
		if b.tat.CompareAndSwap(tat, next) {
			return Decision{
				Allowed:   true,
				Limit:     b.limit,
				Remaining: int((b.span - (next - now)) / b.interval),
				Reset:     time.Duration(next - now),
			}
		}
	}
}

// DefaultMaxKeys bounds the number of per-key buckets a KeyedTokenBucket keeps.
const DefaultMaxKeys = 65536

// keyShards spreads the key map over independently locked shards.
const keyShards = 64

// KeyedTokenBucket keeps one TokenBucket per key (client IP, API key, ...).
// The buckets themselves are lock-free; the key map is split into shards,
// each a small LRU guarded by its own mutex.
//
// Keys go through NormalizeKey first, so a key costs at most a few dozen
// bytes however long the client-supplied value is. Memory is bounded by
// maxKeys: when a shard is full its least recently used bucket is dropped.
// An evicted key starts again with a full bucket, so a flood of new keys can
// at worst make the limiter more lenient for the evicted keys; it can never
// make it reject a client it has not seen.
type KeyedTokenBucket struct {
	limit    int
	window   time.Duration
	now      Clock
	perShard int
	shards   [keyShards]keyShard
}

type keyShard struct {
	mu    sync.Mutex
	items map[string]*list.Element // value: *keyEntry
	lru   list.List                // front: most recently used
}

type keyEntry struct {
	key    string
	bucket *TokenBucket
}

// NewKeyedTokenBucket returns a per-key token bucket set. maxKeys <= 0 uses
// DefaultMaxKeys; now may be nil for the wall clock.
func NewKeyedTokenBucket(limit int, window time.Duration, maxKeys int, now Clock) *KeyedTokenBucket {
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	if now == nil {
		now = time.Now
	}
	k := &KeyedTokenBucket{
		limit:    limit,
		window:   window,
		now:      now,
		perShard: max((maxKeys+keyShards-1)/keyShards, 1),
	}
	for i := range k.shards {
		k.shards[i].items = make(map[string]*list.Element)
	}
	return k
}

// Allow implements Limiter; the error is always nil.
func (k *KeyedTokenBucket) Allow(_ context.Context, key string) (Decision, error) {
	return k.bucket(NormalizeKey(key)).Take(), nil
}

// Len returns the number of keys currently tracked.
func (k *KeyedTokenBucket) Len() int {
	n := 0
	for i := range k.shards {
		sh := &k.shards[i]
		sh.mu.Lock()
		n += len(sh.items)
		sh.mu.Unlock()
	}
	return n
}

func (k *KeyedTokenBucket) bucket(key string) *TokenBucket {
	sh := &k.shards[shardOf(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if el, ok := sh.items[key]; ok {
		sh.lru.MoveToFront(el)
		return el.Value.(*keyEntry).bucket
	}
	if len(sh.items) >= k.perShard {
		if el := sh.lru.Back(); el != nil {
			sh.lru.Remove(el)
			delete(sh.items, el.Value.(*keyEntry).key)
		}
	}
	b := NewTokenBucket(k.limit, k.window, k.now)
	sh.items[key] = sh.lru.PushFront(&keyEntry{key: key, bucket: b})
	return b
}

// shardOf hashes a key to a shard (FNV-1a).
func shardOf(key string) int {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % keyShards)
}

// maxRawKey is the longest key kept verbatim by NormalizeKey.
const maxRawKey = 32

// NormalizeKey maps a client-derived key to a bounded, collision-free form:
// "r:" plus the key itself when it is at most 32 bytes, otherwise "s:" plus
// the hex of the first 16 bytes of its SHA-256. The prefixes keep the two
// forms apart, so a raw key can never equal the digest form of another key.
// The result is stable across processes, as every replica must agree on it.
func NormalizeKey(key string) string {
	if len(key) <= maxRawKey {
		return "r:" + key
	}
	sum := sha256.Sum256([]byte(key))
	return "s:" + hex.EncodeToString(sum[:16])
}
