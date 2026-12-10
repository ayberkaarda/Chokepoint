package loadgen

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// LateAfter is how far behind its intended time a send may start before it
// is counted as late: the scheduler, or the in-flight cap, was behind.
const LateAfter = 10 * time.Millisecond

// Run statuses.
const (
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusStopped   = "stopped"
)

// Outcome kinds beyond status classes.
const (
	errTimeout    = "timeout"
	errConnection = "connection"
	errMissed     = "missed"
)

// second holds one second of a run. Sends, outcomes and latencies belong to
// the second the request was scheduled in (its intended send time); done
// counts HTTP answers that finished during this wall-clock second
// (throughput) and good those of them with a status below 400 (goodput).
type second struct {
	// peakInFlight and peakQueue are the most requests in flight and
	// intended sends waiting for a slot seen by the sampler this second.
	peakInFlight, peakQueue              int64
	offered, sent, missed, late, expired int64
	done, good                           int64
	codes                                [6]int64 // status classes of requests scheduled this second
	timeouts, connErrs                   int64
	lat, svc                             stats.Histogram
}

// tally is the aggregate of a phase or of the whole run.
type tally struct {
	offered, sent, missed, late, canceled, expired int64
	codes                                          [6]int64
	timeouts, connErrs                             int64
	lat, svc                                       stats.Histogram
}

// Run is one load run. Its methods are safe for concurrent use.
type Run struct {
	id      string
	c       *compiled
	client  *http.Client
	created time.Time
	tr      *runTracer // nil when tracing is off
	// inFlight counts requests sent and not yet answered; queue is the
	// open-model queue of intended sends (nil before it exists).
	inFlight atomic.Int64
	queue    atomic.Pointer[chan job]

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	status   string
	started  time.Time // monotonic origin of every offset
	ended    time.Time
	stopped  bool
	secs     []*second
	phases   []tally
	total    tally
	curPhase int
	final    *Report // set once the run has ended; the fields above are then released

	pace pacer // spaces the sends of closed stages to Limits.MaxRPS
}

// pacer hands out send times at least interval apart, so the workers of a
// closed stage together never send faster than the operator's MaxRPS (open
// stages are refused above it when the scenario is validated).
type pacer struct {
	mu       sync.Mutex
	interval time.Duration // 0: no pacing
	next     time.Time
}

// reset forgets earlier reservations; a phase starts with a fresh schedule.
func (p *pacer) reset() {
	p.mu.Lock()
	p.next = time.Time{}
	p.mu.Unlock()
}

// reserve returns the earliest time the caller may send, at or after now.
func (p *pacer) reserve(now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.interval <= 0 {
		return now
	}
	if p.next.Before(now) {
		p.next = now
	}
	at := p.next
	p.next = at.Add(p.interval)
	return at
}

func newRun(id string, c *compiled, client *http.Client, parent context.Context) *Run {
	ctx, cancel := context.WithCancel(parent)
	// Room for the scheduled seconds plus the longest a request may take.
	n := int((c.total+c.timeout)/time.Second) + 2
	var interval time.Duration
	if c.maxRPS > 0 {
		interval = time.Duration(float64(time.Second) / c.maxRPS)
	}
	return &Run{
		id: id, c: c, client: client, created: time.Now().UTC(),
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		status: StatusRunning,
		secs:   make([]*second, 0, n),
		phases: make([]tally, len(c.phases)),
		pace:   pacer{interval: interval},
	}
}

// ID returns the run's identifier.
func (r *Run) ID() string { return r.id }

// Done is closed when the run has ended and its final report is ready.
func (r *Run) Done() <-chan struct{} { return r.done }

// Stop cancels the run: nothing more is sent and requests in flight are
// abandoned (counted as canceled). It is a no-op once the run has ended.
func (r *Run) Stop() {
	r.mu.Lock()
	if r.final == nil {
		r.stopped = true
	}
	r.mu.Unlock()
	r.cancel()
}

// job is one intended send.
type job struct {
	intended time.Time
	phase    int
}

// execute runs every phase in turn, waits for requests in flight and builds
// the final report. It is the run's only long-lived goroutine besides its
// workers.
func (r *Run) execute(onEnd func(*Run)) {
	defer r.cancel()
	r.mu.Lock()
	r.started = time.Now()
	r.mu.Unlock()

	var wg sync.WaitGroup
	queue := make(chan job, r.c.queueSize)
	r.queue.Store(&queue)
	pool := &openPool{run: r, queue: queue, max: r.c.maxInFlight, wg: &wg}
	stopSampler := r.sampleLoad()
	for i := range r.c.phases {
		if r.ctx.Err() != nil {
			break
		}
		r.mu.Lock()
		r.curPhase = i
		r.mu.Unlock()
		ph := &r.c.phases[i]
		r.tr.phase(i, ph.model)
		if ph.model == ModelOpen {
			r.schedule(i, pool)
		} else {
			r.closed(i)
		}
	}
	close(queue)
	wg.Wait()
	stopSampler()
	r.client.CloseIdleConnections()

	r.mu.Lock()
	r.ended = time.Now()
	if r.stopped {
		r.status = StatusStopped
	} else {
		r.status = StatusCompleted
	}
	r.final = r.reportLocked()
	r.secs, r.phases, r.total = nil, nil, tally{}
	final := r.final
	r.mu.Unlock()
	r.tr.end(final)
	// Done before onEnd, so the manager already sees this run as finished.
	close(r.done)
	if onEnd != nil {
		onEnd(r)
	}
}

// openPool sends queued intended sends with at most max workers, started
// on demand; a worker serves the queue until it is closed.
type openPool struct {
	run     *Run
	queue   chan job
	max     int
	workers int          // started so far; only the scheduler touches it
	idle    atomic.Int64 // workers waiting on the queue
	wg      *sync.WaitGroup
}

func (p *openPool) submit(j job) bool {
	select {
	case p.queue <- j:
	default:
		return false
	}
	if p.idle.Load() == 0 && p.workers < p.max {
		p.workers++
		p.wg.Add(1)
		go p.work()
	}
	return true
}

func (p *openPool) work() {
	defer p.wg.Done()
	for {
		p.idle.Add(1)
		j, ok := <-p.queue
		p.idle.Add(-1)
		if !ok {
			return
		}
		if p.run.ctx.Err() != nil {
			p.run.recordCanceled(j.phase)
			continue
		}
		// A send that waited longer than the request timeout is not sent: a
		// client with that timeout would have given up by now. It counts as
		// a timeout with its whole wait as latency.
		if time.Since(j.intended) >= p.run.c.timeout {
			p.run.recordExpired(j.phase, j.intended)
			continue
		}
		p.run.send(j.phase, j.intended)
	}
}

// schedule fires the intended sends of open phase i at their intended times.
// A send that finds the queue full is counted as missed; one the scheduler
// is late for is still sent and measured from its intended time.
func (r *Run) schedule(i int, pool *openPool) {
	ph := &r.c.phases[i]
	origin := r.started.Add(ph.start)
	t := time.NewTimer(time.Hour)
	defer t.Stop()
	for k := 0; ; k++ {
		off, ok := ph.arrival(k)
		if !ok {
			break
		}
		intended := origin.Add(off)
		if d := time.Until(intended); d > 0 {
			t.Reset(d)
			select {
			case <-r.ctx.Done():
				return
			case <-t.C:
			}
		} else if r.ctx.Err() != nil {
			return
		}
		queued := pool.submit(job{intended: intended, phase: i})
		r.recordOffered(i, intended, queued)
	}
	// Wait out the rest of the phase so the next one starts on time.
	if d := time.Until(origin.Add(ph.dur)); d > 0 {
		t.Reset(d)
		select {
		case <-r.ctx.Done():
		case <-t.C:
		}
	}
}

// closed runs closed phase i: workers that send, wait for the answer, think
// and send again, their number following the phase's concurrency profile.
// When the phase ends each worker finishes its request in flight and leaves;
// closed returns once they all have, so phases never overlap and the
// concurrency never exceeds the profile.
func (r *Run) closed(i int) {
	var wg sync.WaitGroup
	defer wg.Wait()
	ph := &r.c.phases[i]
	origin := r.started.Add(ph.start)
	end := origin.Add(ph.dur)
	var target atomic.Int64
	var mu sync.Mutex
	alive := make([]bool, max(ph.conc0, ph.conc1))
	r.pace.reset()
	worker := func(w int) {
		defer wg.Done()
		defer func() {
			mu.Lock()
			alive[w] = false
			mu.Unlock()
		}()
		think := time.NewTimer(time.Hour)
		defer think.Stop()
		for r.ctx.Err() == nil && time.Now().Before(end) && int64(w) < target.Load() {
			// Wait for a send slot under the run's rate cap; a slot past
			// the phase end means this worker is done.
			if at := r.pace.reserve(time.Now()); at.After(time.Now()) {
				if !at.Before(end) {
					return
				}
				think.Reset(time.Until(at))
				select {
				case <-r.ctx.Done():
					return
				case <-think.C:
				}
			}
			r.send(i, time.Now())
			if ph.think > 0 {
				// Think time never runs past the phase end, so the next phase
				// starts on time.
				wait := min(ph.think, time.Until(end))
				if wait <= 0 {
					return
				}
				think.Reset(wait)
				select {
				case <-r.ctx.Done():
					return
				case <-think.C:
				}
			}
		}
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		now := time.Now()
		if !now.Before(end) {
			return
		}
		n := ph.concurrencyAt(now.Sub(origin))
		target.Store(int64(n))
		mu.Lock()
		for w := 0; w < n; w++ {
			if !alive[w] {
				alive[w] = true
				wg.Add(1)
				go worker(w)
			}
		}
		mu.Unlock()
		select {
		case <-r.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// send performs one request scheduled for intended and records it.
func (r *Run) send(phase int, intended time.Time) {
	c := r.c
	var body io.Reader = http.NoBody
	if len(c.body) > 0 {
		body = bytes.NewReader(c.body)
	}
	ctx, cancel := context.WithTimeout(r.ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, c.method, c.base+c.sc.Path, body)
	if err != nil {
		r.recordOutcome(phase, intended, time.Now(), time.Now(), 0, errConnection)
		return
	}
	for k, v := range c.header {
		req.Header[k] = v
	}
	sendOnce(req)
	span := r.tr.start(req, intended)
	start := time.Now()
	r.inFlight.Add(1)
	defer r.inFlight.Add(-1)
	resp, err := r.client.Do(req)
	status, kind := 0, ""
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		status = resp.StatusCode
	}
	end := time.Now()
	switch {
	case err == nil:
	case r.ctx.Err() != nil:
		finishSpan(span, 0, "canceled")
		r.recordCanceled(phase)
		return
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		kind = errTimeout
	default:
		kind = errConnection
	}
	finishSpan(span, status, kind)
	r.recordOutcome(phase, intended, start, end, status, kind)
}

// loadSampleEvery is how often the in-flight count and the queue depth are
// sampled; each second keeps the highest sample.
const loadSampleEvery = 100 * time.Millisecond

// sampleLoad starts sampling the requests in flight and the queue depth
// into the per-second series; the returned function stops it and waits.
func (r *Run) sampleLoad() (stop func()) {
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		t := time.NewTicker(loadSampleEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				n := r.inFlight.Load()
				var q int64
				if p := r.queue.Load(); p != nil {
					q = int64(len(*p))
				}
				r.mu.Lock()
				if s := r.sec(now); s != nil && r.final == nil {
					s.peakInFlight = max(s.peakInFlight, n)
					s.peakQueue = max(s.peakQueue, q)
				}
				r.mu.Unlock()
			}
		}
	}()
	return func() { close(done); <-exited }
}

// sec returns the second at offset t from the start, growing the series as
// needed; nil past its capacity. r.mu must be held.
func (r *Run) sec(t time.Time) *second {
	i := int(t.Sub(r.started) / time.Second)
	if i < 0 {
		i = 0
	}
	if i >= cap(r.secs) || r.secs == nil {
		return nil
	}
	for len(r.secs) <= i {
		r.secs = append(r.secs, new(second))
	}
	return r.secs[i]
}

func (r *Run) recordOffered(phase int, intended time.Time, queued bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return
	}
	s, t := r.sec(intended), &r.phases[phase]
	t.offered++
	r.total.offered++
	if s != nil {
		s.offered++
	}
	if !queued {
		t.missed++
		r.total.missed++
		if s != nil {
			s.missed++
		}
	}
}

func (r *Run) recordCanceled(phase int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return
	}
	r.phases[phase].canceled++
	r.total.canceled++
}

func (r *Run) recordOutcome(phase int, intended, start, end time.Time, status int, kind string) {
	model := r.c.phases[phase].model
	lat, svc := end.Sub(intended), end.Sub(start)
	late := model == ModelOpen && start.Sub(intended) > LateAfter
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return
	}
	for _, t := range []*tally{&r.phases[phase], &r.total} {
		t.sent++
		if model == ModelClosed {
			t.offered++
		}
		if late {
			t.late++
		}
		addOutcome(&t.codes, &t.timeouts, &t.connErrs, status, kind)
		t.lat.Record(lat)
		t.svc.Record(svc)
	}
	if s := r.sec(intended); s != nil {
		s.sent++
		if model == ModelClosed {
			s.offered++
		}
		if late {
			s.late++
		}
		addOutcome(&s.codes, &s.timeouts, &s.connErrs, status, kind)
		s.lat.Record(lat)
		s.svc.Record(svc)
	}
	if s := r.sec(end); s != nil && kind == "" {
		s.done++
		if status >= 100 && status < 400 {
			s.good++
		}
	}
}

func addOutcome(codes *[6]int64, timeouts, connErrs *int64, status int, kind string) {
	switch kind {
	case errTimeout:
		*timeouts++
	case errConnection:
		*connErrs++
	default:
		if status >= 100 && status <= 599 {
			codes[status/100]++
		} else {
			codes[0]++
		}
	}
}

// recordExpired records an intended send that waited in the queue longer
// than the request timeout: a timeout whose latency is the wait, never sent.
func (r *Run) recordExpired(phase int, intended time.Time) {
	lat := time.Since(intended)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.final != nil {
		return
	}
	for _, t := range []*tally{&r.phases[phase], &r.total} {
		t.expired++
		t.timeouts++
		t.lat.Record(lat)
	}
	if s := r.sec(intended); s != nil {
		s.expired++
		s.timeouts++
		s.lat.Record(lat)
	}
}

// sendOnce makes req non-replayable, so that the transport never sends it a
// second time. Go's transport silently retries a replayable request (no body
// or a rewindable one, with an idempotent method) when a reused keep-alive
// connection is closed without an answer, as a drop fault does: the target
// would see more requests than the run reports and a failure would be hidden
// behind the retry's answer. A request with a body loses its GetBody; one
// without gets a body that is empty but is not http.NoBody, which the
// transport finds empty by reading it and still sends without a body.
// Idempotency keys, which also make a request replayable, cannot be set by a
// scenario.
func sendOnce(req *http.Request) {
	if req.Body != nil && req.Body != http.NoBody {
		req.GetBody = nil
		return
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodDelete:
		req.Body, req.GetBody, req.ContentLength = emptyBody{}, nil, 0
	}
}

// emptyBody is an empty request body that is not http.NoBody.
type emptyBody struct{}

func (emptyBody) Read([]byte) (int, error) { return 0, io.EOF }
func (emptyBody) Close() error             { return nil }
