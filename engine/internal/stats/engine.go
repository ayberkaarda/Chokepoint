package stats

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const defaultHistory = 5 * time.Minute

// Option configures an Engine.
type Option func(*Engine)

// WithClock sets the time source. It defaults to time.Now.
func WithClock(now func() time.Time) Option {
	return func(e *Engine) {
		if now != nil {
			e.clock = now
		}
	}
}

// WithHistory sets how much history is kept per route, rounded up to whole
// seconds. It bounds the longest window Snapshot and Series can answer. The
// default is five minutes.
func WithHistory(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.history = int64((d + time.Second - 1) / time.Second)
		}
	}
}

// Engine records per-route request outcomes and answers windowed queries.
// All methods are safe for concurrent use.
type Engine struct {
	clock   func() time.Time
	history int64 // seconds of history answered by queries
	ringLen int64 // slots per route; one more than history

	mu     sync.Mutex // serialises route additions and removals
	routes atomic.Pointer[map[string]*route]
}

// New returns an Engine with the given options applied.
func New(opts ...Option) *Engine {
	e := &Engine{
		clock:   time.Now,
		history: int64(defaultHistory / time.Second),
	}
	for _, o := range opts {
		o(e)
	}
	e.ringLen = e.history + 1
	m := map[string]*route{}
	e.routes.Store(&m)
	return e
}

type route struct {
	created int64      // unix nanoseconds of the first record
	mu      sync.Mutex // guards lazy slot allocation
	slots   []atomic.Pointer[slot]
}

// slot holds one second of data. sec is the unix second it currently holds,
// or -1 while it is being cleared.
type slot struct {
	sec    atomic.Int64
	mu     sync.Mutex // serialises clearing
	count  atomic.Int64
	errors atomic.Int64
	max    atomic.Int64
	codes  [6]atomic.Int64
	stages [numStages]atomic.Int64
	hist   [numBuckets]atomic.Uint32
}

// Record adds one finished request for route with its status code and
// latency. A negative latency counts as zero.
func (e *Engine) Record(name string, status int, d time.Duration) {
	now := e.clock().UnixNano()
	r := e.lookup(name, now)
	s := r.slotFor(floorSec(now), e.ringLen)
	if s == nil {
		return
	}
	ns := int64(d)
	if ns < 0 {
		ns = 0
	}
	s.count.Add(1)
	cls := statusClass(status)
	if cls == 5 {
		s.errors.Add(1)
	}
	s.codes[cls].Add(1)
	s.hist[bucketIndex(ns)].Add(1)
	for {
		cur := s.max.Load()
		if ns <= cur || s.max.CompareAndSwap(cur, ns) {
			break
		}
	}
}

// Note counts one decision of a chain stage for route (a request refused by
// the limiter or the breaker, an injected fault, a retry or a hedge) in the
// current second. It does not count as a request: Record does that.
func (e *Engine) Note(name string, st Stage) {
	if st < 0 || st >= numStages {
		return
	}
	now := e.clock().UnixNano()
	if s := e.lookup(name, now).slotFor(floorSec(now), e.ringLen); s != nil {
		s.stages[st].Add(1)
	}
}

// Routes returns the names of all routes with recorded data, sorted.
func (e *Engine) Routes() []string {
	m := *e.routes.Load()
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Forget drops a route and all of its data. A later Record starts it afresh.
func (e *Engine) Forget(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	old := *e.routes.Load()
	if _, ok := old[name]; !ok {
		return
	}
	m := make(map[string]*route, len(old))
	for k, v := range old {
		if k != name {
			m[k] = v
		}
	}
	e.routes.Store(&m)
}

func (e *Engine) lookup(name string, now int64) *route {
	if r, ok := (*e.routes.Load())[name]; ok {
		return r
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	old := *e.routes.Load()
	if r, ok := old[name]; ok {
		return r
	}
	r := &route{created: now, slots: make([]atomic.Pointer[slot], e.ringLen)}
	m := make(map[string]*route, len(old)+1)
	for k, v := range old {
		m[k] = v
	}
	m[name] = r
	e.routes.Store(&m)
	return r
}

func (e *Engine) get(name string) *route {
	return (*e.routes.Load())[name]
}

// slotFor returns the slot for unix second sec, clearing a recycled slot
// first. It returns nil when the ring position already holds a later second
// (the clock went backwards by more than the history).
func (r *route) slotFor(sec, ringLen int64) *slot {
	p := &r.slots[ringIndex(sec, ringLen)]
	s := p.Load()
	if s == nil {
		r.mu.Lock()
		s = p.Load()
		if s == nil {
			s = new(slot)
			s.sec.Store(sec)
			p.Store(s)
		}
		r.mu.Unlock()
	}
	if s.sec.Load() == sec {
		return s
	}
	return s.reset(sec)
}

func (s *slot) reset(sec int64) *slot {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.sec.Load()
	if cur == sec {
		return s
	}
	if cur > sec {
		return nil
	}
	s.sec.Store(-1)
	s.count.Store(0)
	s.errors.Store(0)
	s.max.Store(0)
	for i := range s.codes {
		s.codes[i].Store(0)
	}
	for i := range s.stages {
		s.stages[i].Store(0)
	}
	for i := range s.hist {
		s.hist[i].Store(0)
	}
	s.sec.Store(sec)
	return s
}

// testHookAfterCopy, when set by a test, runs between copying a slot and
// re-checking its second in route.add.
var testHookAfterCopy func()

// agg is a merged view of one or more slots.
type agg struct {
	count, errors int64
	max           int64
	codes         [6]int64
	stages        [numStages]int64
	histTotal     uint64
	hist          [numBuckets]uint64
}

// add merges the slot for unix second sec into a, if the ring still holds
// that second. tmp is scratch space so a torn copy can be discarded.
func (r *route) add(a *agg, sec, ringLen int64, tmp *agg) bool {
	s := r.slots[ringIndex(sec, ringLen)].Load()
	if s == nil || s.sec.Load() != sec {
		return false
	}
	*tmp = agg{}
	tmp.count = s.count.Load()
	tmp.errors = s.errors.Load()
	tmp.max = s.max.Load()
	for i := range s.codes {
		tmp.codes[i] = s.codes[i].Load()
	}
	for i := range s.stages {
		tmp.stages[i] = s.stages[i].Load()
	}
	for i := range s.hist {
		c := uint64(s.hist[i].Load())
		tmp.hist[i] = c
		tmp.histTotal += c
	}
	if testHookAfterCopy != nil {
		testHookAfterCopy()
	}
	if s.sec.Load() != sec {
		return false
	}
	a.count += tmp.count
	a.errors += tmp.errors
	if tmp.max > a.max {
		a.max = tmp.max
	}
	for i := range tmp.codes {
		a.codes[i] += tmp.codes[i]
	}
	for i := range tmp.stages {
		a.stages[i] += tmp.stages[i]
	}
	if tmp.histTotal > 0 {
		for i := range tmp.hist {
			a.hist[i] += tmp.hist[i]
		}
		a.histTotal += tmp.histTotal
	}
	return true
}

func (a *agg) quantile(q float64) time.Duration {
	return time.Duration(quantile(&a.hist, a.histTotal, a.max, q))
}

// windowSeconds converts a window into a whole number of seconds within
// [1, history]. A non-positive window means the full history.
func (e *Engine) windowSeconds(d time.Duration) int64 {
	if d <= 0 {
		return e.history
	}
	n := int64((d + time.Second - 1) / time.Second)
	if n > e.history {
		n = e.history
	}
	return n
}

// Snapshot summarises a route over the trailing window, which is rounded up
// to whole seconds and capped at the configured history. The window is made
// of complete seconds only: it ends where the current, still running second
// begins, so a one-second window is the last full second and every figure
// (count, RPS, percentiles) describes the same span. A non-positive window
// means the full history. RPS divides the count by the window's seconds, or
// by the complete seconds since the route's first sample when that is
// shorter (at least one). Unknown routes yield an empty snapshot.
func (e *Engine) Snapshot(name string, window time.Duration) Snapshot {
	secs := e.windowSeconds(window)
	snap := Snapshot{
		Route:   name,
		Window:  time.Duration(secs) * time.Second,
		Buckets: []Bucket{},
		Codes:   map[int]int64{},
	}
	r := e.get(name)
	if r == nil {
		return snap
	}
	cur := floorSec(e.clock().UnixNano())
	a, tmp := new(agg), new(agg)
	first := cur - secs // oldest complete second in the window
	for sec := first; sec < cur; sec++ {
		r.add(a, sec, e.ringLen, tmp)
	}

	snap.Count = a.count
	snap.Errors = a.errors
	if a.count > 0 {
		snap.ErrorRate = float64(a.errors) / float64(a.count)
	}
	span := secs
	if c := floorSec(r.created); c > first {
		span = cur - c
	}
	snap.RPS = float64(a.count) / float64(max(span, 1))

	snap.Max = time.Duration(a.max)
	snap.P50 = a.quantile(0.50)
	snap.P95 = a.quantile(0.95)
	snap.P99 = a.quantile(0.99)
	for i, c := range a.codes {
		if c > 0 {
			snap.Codes[i] = c
		}
	}
	snap.Buckets = displayHistogram(&a.hist)
	snap.Stages = stagesOf(&a.stages)
	return snap
}

// Quantile returns the latency quantile q (in [0, 1]) of a route over the
// trailing window, made of complete seconds like Snapshot's, and the number
// of samples it is based on. It skips the display histogram and the status
// counts, so it is cheaper than Snapshot; unknown routes yield 0, 0.
func (e *Engine) Quantile(name string, window time.Duration, q float64) (time.Duration, int64) {
	r := e.get(name)
	if r == nil {
		return 0, 0
	}
	secs := e.windowSeconds(window)
	cur := floorSec(e.clock().UnixNano())
	a, tmp := new(agg), new(agg)
	for sec := cur - secs; sec < cur; sec++ {
		r.add(a, sec, e.ringLen, tmp)
	}
	return a.quantile(q), a.count
}

// Series returns one point per second for the trailing seconds (capped at the
// configured history), oldest first and ending with the last complete second
// (the one before the current, still running second).
// Seconds without data are zero-filled. Unknown routes yield zero points.
func (e *Engine) Series(name string, seconds int) []Point {
	secs := int64(seconds)
	if secs < 1 {
		secs = 1
	}
	if secs > e.history {
		secs = e.history
	}
	cur := floorSec(e.clock().UnixNano())
	pts := make([]Point, 0, secs)
	r := e.get(name)
	var a, tmp *agg
	if r != nil {
		a, tmp = new(agg), new(agg)
	}
	for sec := cur - secs; sec < cur; sec++ {
		p := Point{Time: time.Unix(sec, 0).UTC()}
		if r != nil {
			*a = agg{}
			if r.add(a, sec, e.ringLen, tmp) {
				p.Count = a.count
				p.Errors = a.errors
				p.P50 = a.quantile(0.50)
				p.P95 = a.quantile(0.95)
				p.P99 = a.quantile(0.99)
			}
		}
		pts = append(pts, p)
	}
	return pts
}

// displayHistogram groups the fine buckets between the first and last
// non-empty one into at most displayBuckets contiguous runs and returns the
// non-empty ones. Because fine buckets are log-linear, runs are roughly
// evenly spaced on a log scale.
func displayHistogram(hist *[numBuckets]uint64) []Bucket {
	lo, hi := -1, -1
	for i, c := range hist {
		if c > 0 {
			if lo < 0 {
				lo = i
			}
			hi = i
		}
	}
	out := []Bucket{}
	if lo < 0 {
		return out
	}
	span := hi - lo + 1
	group := (span + displayBuckets - 1) / displayBuckets
	for start := lo; start <= hi; start += group {
		end := start + group - 1
		if end > hi {
			end = hi
		}
		var sum uint64
		for i := start; i <= end; i++ {
			sum += hist[i]
		}
		if sum > 0 {
			out = append(out, Bucket{
				UpperBound: time.Duration(bucketUpper(end)),
				Count:      int64(sum), //nolint:gosec // bucket sums are request counts, far below MaxInt64
			})
		}
	}
	return out
}

func statusClass(status int) int {
	if status < 100 || status > 599 {
		return 0
	}
	return status / 100
}

func floorSec(ns int64) int64 {
	s := ns / int64(time.Second)
	if ns%int64(time.Second) < 0 {
		s--
	}
	return s
}

func ringIndex(sec, n int64) int64 {
	i := sec % n
	if i < 0 {
		i += n
	}
	return i
}
