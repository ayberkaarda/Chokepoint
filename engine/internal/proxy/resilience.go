package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/budget"
	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// Retry and hedging constants.
const (
	// MaxReplayBody is the largest request body a retry can resend: such a
	// body (with a known length) is read in full before the first attempt.
	// Larger or chunked bodies are streamed and never retried.
	MaxReplayBody = 64 << 10
	// MaxReplayBuffered caps the request bytes buffered for retries across
	// all requests in flight; a body that does not fit is streamed instead
	// (and not retried).
	MaxReplayBuffered = 32 << 20
	// hedgeWindow is the trailing window of the latency percentile a hedge
	// delay follows; hedgeMinSamples the samples it needs before it is
	// trusted (max_delay is used until then); hedgeRefresh how often the
	// delay is re-read from the stats engine.
	hedgeWindow     = 10 * time.Second
	hedgeMinSamples = 50
	hedgeRefresh    = time.Second
	// drainLimit and drainTimeout bound the reading of a discarded response
	// body, which keeps its connection reusable when the body is small.
	drainLimit   = 4 << 10
	drainTimeout = 50 * time.Millisecond
)

// errDiscarded cancels attempts whose answer is not used: hedges that lost
// the race and attempts that are retried.
var errDiscarded = errors.New("attempt discarded")

// resilience is the retry and hedge state of one compiled route. The
// budgets outlive a reload when the route keeps its ID and the settings they
// were built for (see newResilience).
type resilience struct {
	retryCfg *config.Retry
	hedgeCfg *config.Hedge

	// Retry; retryBudget is nil when the route has no retry rule.
	attempts    int
	connect     bool      // retry on connect errors
	statuses    [100]bool // retry on 500 + i
	backoff     time.Duration
	retryBudget *budget.Budget

	// Hedge; hedgeBudget is nil when the route has no hedge rule.
	hedge       config.HedgeSettings
	hedgeBudget *budget.Budget
	delayNs     atomic.Int64 // cached percentile delay
	delayAt     atomic.Int64 // UnixNano of the last refresh
}

// newResilience compiles a route's retry and hedge rules. prev is the state
// of the route with the same ID in the table being replaced: when both rules
// are unchanged it is reused as is, otherwise the budget of an unchanged
// rule is carried over, so a reload does not refill or reset a budget.
func newResilience(rule *config.Route, prev *resilience) *resilience {
	if rule == nil || (rule.Retry == nil && rule.Hedge == nil) {
		return nil
	}
	if prev != nil && prev.retryCfg.Equal(rule.Retry) && prev.hedgeCfg.Equal(rule.Hedge) {
		return prev
	}
	rs := &resilience{}
	if rc := rule.Retry; rc != nil {
		c := *rc
		c.On = slices.Clone(rc.On)
		rs.retryCfg = &c
		rs.attempts = c.Attempts
		for _, cond := range c.Conditions() {
			if cond == config.RetryConnectError {
				rs.connect = true
			} else if n, err := strconv.Atoi(cond); err == nil && n >= 500 && n <= 599 {
				rs.statuses[n-500] = true
			}
		}
		rs.backoff = c.Backoff
		if rs.backoff == 0 {
			rs.backoff = config.DefaultRetryBackoff
		}
		if prev != nil && prev.retryCfg.Equal(rc) {
			rs.retryBudget = prev.retryBudget
		} else {
			rs.retryBudget = budget.New(c.BudgetRatio, c.MinPerSecond)
		}
	}
	if hc := rule.Hedge; hc != nil {
		c := *hc
		rs.hedgeCfg = &c
		rs.hedge = c.Settings()
		if prev != nil && prev.hedgeCfg.Equal(hc) {
			rs.hedgeBudget = prev.hedgeBudget
			rs.delayNs.Store(prev.delayNs.Load())
			rs.delayAt.Store(prev.delayAt.Load())
		} else {
			rs.hedgeBudget = budget.New(rs.hedge.BudgetRatio, 0)
		}
	}
	return rs
}

// plan says what the route's rules may do with one request.
type plan struct {
	retry       bool // the request may be retried
	connectOnly bool // only after a connect error (the request is not idempotent)
	body        bool // the body is buffered so it can be resent
	hedge       bool // a hedged copy may be sent
}

// plan applies the safety rules. Never retried or hedged: upgrades, bodies
// of unknown length or above MaxReplayBody (they are streamed), and bodies
// sent with Expect (the upstream must be able to refuse them before the
// upload, so the proxy does not read them first). Retried: requests without
// a body or with a body of at most MaxReplayBody; a request that is not
// idempotent (see idempotent) only after a connect error, when the upstream
// cannot have seen it. Hedged: safe requests (GET, HEAD, OPTIONS) without a
// body only: a hedged DELETE or PUT could hand the client the second copy's
// answer (404 after the first copy deleted) instead of the effective one.
func (rs *resilience) plan(r *http.Request) plan {
	var pl plan
	if headerHasToken(r.Header, "Connection", "upgrade") {
		return pl
	}
	noBody := r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0
	replayable := noBody || (r.ContentLength > 0 && r.ContentLength <= MaxReplayBody && r.Header.Get("Expect") == "")
	idem := idempotent(r)
	if rs.retryBudget != nil && replayable && (idem || rs.connect) {
		pl.retry, pl.connectOnly, pl.body = true, !idem, !noBody
	}
	pl.hedge = rs.hedgeBudget != nil && noBody && safeMethod(r.Method)
	return pl
}

// safeMethod reports the methods a hedge may duplicate: safe ones (RFC 9110
// section 9.2.1) whose answer does not depend on which copy ran first.
func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// idempotent reports whether r may be sent twice: an idempotent method
// (RFC 9110 section 9.2.2) or an Idempotency-Key header, the convention
// net/http's transport follows too. The key counts only if it reaches the
// upstream: one the client names in Connection is hop-by-hop and removed
// before forwarding (removeHopHeaders), leaving nothing to de-duplicate on.
func idempotent(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return true
	}
	for _, key := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
		if _, ok := r.Header[key]; ok && !headerHasToken(r.Header, "Connection", key) {
			return true
		}
	}
	return false
}

// attempt is one request sent upstream for a client request.
type attempt struct {
	target *url.URL
	hedge  bool
	ctx    context.Context
	cancel context.CancelCauseFunc
	out    *http.Request
	resp   *http.Response
	err    error
	start  time.Time
	took   time.Duration // time to headers (or to the error)
	done   bool          // its result reached the race (main goroutine only)
	// span is the attempt's client span, nil when tracing is off; ended
	// once, by finish.
	span  trace.Span
	ended sync.Once
}

func (p *Proxy) newAttempt(r *http.Request, rt *Route, target *url.URL, h http.Header, payload []byte, n int, hedge bool) *attempt {
	a := &attempt{target: target, hedge: hedge, start: time.Now()}
	a.ctx, a.cancel = context.WithCancelCause(r.Context())
	if p.tracer != nil {
		h = h.Clone() // each attempt sends its own traceparent
	}
	a.out = outbound(a.ctx, r, target, h)
	a.span = p.startClientSpan(r.Context(), rt, a.out, n, hedge)
	if payload == nil {
		a.out.Body, a.out.ContentLength, a.out.GetBody = nil, 0, nil
	} else {
		a.out.Body = io.NopCloser(bytes.NewReader(payload))
		a.out.ContentLength = int64(len(payload))
		a.out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(payload)), nil }
	}
	return a
}

// run sends the attempt; the route timeout bounds its wait for headers.
func (a *attempt) run(rt http.RoundTripper, timeout time.Duration) {
	ht := newHeaderTimer(timeout, func() { a.cancel(errUpstreamTimeout) })
	ht.start()
	resp, err := rt.RoundTrip(a.out)
	a.took = time.Since(a.start)
	if fired := ht.stop(); fired && err == nil {
		_ = resp.Body.Close()
		resp, err = nil, errUpstreamTimeout
	}
	a.resp, a.err = resp, err
}

// finish ends the attempt's client span with state (an attempt outcome or
// ""). Only the goroutine that ran the attempt, or the race after receiving
// its result, may call it with withResult set: the attempt's result is read
// then. Others pass false (a cancelled loser still in flight).
func (a *attempt) finish(state string, withResult bool) {
	if a.span == nil {
		return
	}
	a.ended.Do(func() {
		if withResult {
			endClientSpan(a.span, a.ctx, a.resp, a.err, state)
		} else {
			endClientSpan(a.span, a.ctx, nil, nil, state)
		}
	})
}

// discard releases an attempt whose answer is not used. With drain, a small
// body of known length is read first (briefly) so that the connection can be
// reused, which is worth it for a retried answer; race losers are closed at
// once so they never hold up the winner.
func (a *attempt) discard(drain bool) {
	if a.resp != nil {
		if n := a.resp.ContentLength; drain && n >= 0 && n <= drainLimit {
			t := time.AfterFunc(drainTimeout, func() { a.cancel(errDiscarded) })
			_, _ = io.Copy(io.Discard, io.LimitReader(a.resp.Body, drainLimit))
			t.Stop()
		}
		_ = a.resp.Body.Close()
	}
	a.cancel(errDiscarded)
}

// forwardResilient forwards a request on a route with retry or hedge rules:
// attempts (each possibly hedged) are repeated while the answer is
// retryable, the plan allows it, attempts remain and the retry budget has a
// token. Nothing reaches the client before the final attempt is chosen, so a
// retry never follows response bytes. The stages around forwarding see one
// request and one response.
func (p *Proxy) forwardResilient(w http.ResponseWriter, r *http.Request, rt *Route, pl plan) {
	rs := rt.res
	ctx := r.Context()
	ex := exchangeFrom(ctx)
	hdr := outboundHeader(r, "")
	var payload []byte
	if pl.body {
		// The body is read in full first, under the body idle timeout, so
		// that every attempt can resend it.
		// net/http enforces the announced length (a short body is
		// ErrUnexpectedEOF); the read after it reaches EOF, which clears the
		// idle deadline.
		body := newClientBody(w, r.Body, rt.BodyTimeout, func() {})
		b := make([]byte, r.ContentLength)
		_, err := io.ReadFull(body, b)
		if err == nil {
			var one [1]byte
			if _, rerr := body.Read(one[:]); !errors.Is(rerr, io.EOF) {
				err = rerr
			}
		}
		if err != nil {
			p.upstreamError(ctx, w, r, body, rt.Pool.Endpoints()[0].Host, err) // a host, never credentials
			return
		}
		payload = b
		hdr.Del("Expect") // the body is already here
	}
	if pl.hedge {
		rs.hedgeBudget.Deposit()
	}

	var tried []*url.URL
	sent := 0
	var a *attempt
	for n := 1; ; n++ {
		// Only the first round is hedged: a hedged retry would multiply the
		// attempts per request (attempts × (1 + max_extra)); this way a
		// request sends at most attempts + max_extra.
		a = p.race(r, rt, hdr, payload, pl.hedge && n == 1, &tried, &sent)
		reason := rs.retryReason(a)
		if reason == "" || !pl.retry || n >= rs.attempts || ctx.Err() != nil ||
			(pl.connectOnly && reason != config.RetryConnectError) {
			break
		}
		if !rs.retryBudget.TryWithdraw() {
			p.resMet.BudgetExhausted(ctx, rt.Name, telemetry.BudgetRetry)
			SpanEvent(ctx, "retry.budget_exhausted", attribute.String("reason", reason))
			break
		}
		p.resMet.Retry(ctx, rt.Name, reason)
		p.note(rt.Name, stats.StageRetry)
		SpanEvent(ctx, "retry", AttrAttempt.Int(sent+1), attribute.String("reason", reason))
		a.finish(AttemptRetried, true)
		a.discard(true)
		if !sleepCtx(ctx, rs.backoffFor(n)) {
			if ex != nil {
				ex.attempts = sent
			}
			ex.setError(ctx.Err())
			ex.markClientGone()
			return
		}
	}
	defer a.cancel(nil)
	final := ""
	if sent > 1 {
		final = AttemptWon
	}
	// The winner's span ends once its answer has been relayed.
	defer a.finish(final, true)
	if ex != nil {
		ex.target, ex.attempts = a.target, sent
	}
	if sent > 1 {
		w.Header().Set(AttemptsHeader, strconv.Itoa(sent))
	}
	if a.err != nil {
		p.upstreamError(a.ctx, w, r, nil, a.target.Host, a.err)
		return
	}
	defer func() { _ = a.resp.Body.Close() }()
	if err := p.writeResponse(w, r, a.resp, ex, nil); err != nil { // the body was read in advance
		a.err = err // the winner's client span ends failed
	}
	// Credit the retry budget once the response was delivered whole: one cut
	// mid-stream is a failure although its status was healthy.
	if a.resp.StatusCode < 500 && rs.retryBudget != nil && (ex == nil || ex.cut == 0) {
		rs.retryBudget.Deposit()
	}
}

// race sends one attempt and, when hedging is allowed, an extra copy each
// time the hedge delay passes without an answer (up to max_extra, within the
// hedge budget). The first answer wins: response headers that are not
// retryable. A failed attempt is kept while others are still in flight, and
// returned only when none of them answers. The losers are cancelled; each
// releases its own response from its goroutine, so none is leaked.
func (p *Proxy) race(r *http.Request, rt *Route, hdr http.Header, payload []byte, hedge bool, tried *[]*url.URL, sent *int) *attempt {
	rs := rt.res
	start := func(isHedge bool) *attempt {
		*sent++
		a := p.newAttempt(r, rt, rt.Pool.NextExcept(*tried), hdr, payload, *sent, isHedge)
		*tried = append(*tried, a.target)
		return a
	}
	first := start(false)
	if !hedge {
		first.run(p.transport, rt.Timeout)
		p.observeAttempt(rt, first, first.took)
		return first
	}

	results := make(chan *attempt, 1+rs.hedge.MaxExtra)
	var mu sync.Mutex
	closed := false
	launch := func(a *attempt) {
		go func() {
			a.run(p.transport, rt.Timeout)
			mu.Lock()
			if closed {
				mu.Unlock()
				// It answered after another attempt had won.
				a.finish(AttemptCancelled, true)
				a.discard(false)
				return
			}
			results <- a // buffered for every attempt: never blocks
			mu.Unlock()
		}()
	}
	all := []*attempt{first}
	launch(first)
	inflight := 1
	delay := rs.hedgeDelay(p.upstreamLatency, rt.ID())
	timer := time.NewTimer(delay)
	defer timer.Stop()
	timerC := timer.C
	var fallback *attempt
	for {
		select {
		case <-timerC:
			timerC = nil
			if r.Context().Err() != nil {
				continue
			}
			if !rs.hedgeBudget.TryWithdraw() {
				p.resMet.BudgetExhausted(r.Context(), rt.Name, telemetry.BudgetHedge)
				SpanEvent(r.Context(), "hedge.budget_exhausted")
				continue
			}
			h := start(true)
			p.note(rt.Name, stats.StageHedge)
			SpanEvent(r.Context(), "hedge", AttrAttempt.Int(*sent), attribute.Int64("delay_ms", delay.Milliseconds()))
			all = append(all, h)
			inflight++
			launch(h)
			if len(all)-1 < rs.hedge.MaxExtra {
				timer.Reset(delay)
				timerC = timer.C
			}
		case a := <-results:
			inflight--
			a.done = true
			p.observeAttempt(rt, a, a.took)
			if testHookRaceResult != nil {
				testHookRaceResult(func() int { return len(results) })
			}
			if !rs.answered(a) && inflight > 0 {
				if fallback != nil {
					fallback.finish(AttemptLost, true)
					fallback.discard(false)
				}
				fallback = a
				continue
			}
			winner := a
			if fallback != nil {
				// Nothing answered: prefer a response to a transport error.
				if !rs.answered(a) && a.err != nil && fallback.err == nil {
					winner, fallback = fallback, a
				}
				fallback.finish(AttemptLost, true)
				fallback.discard(false)
			}
			mu.Lock()
			closed = true
			mu.Unlock()
			// Results that arrived before closed was set are released here;
			// later ones by their own goroutine.
			for drained := false; !drained; {
				select {
				case x := <-results:
					x.done = true
					p.observeAttempt(rt, x, x.took)
					x.finish(AttemptLost, true)
					x.discard(false)
				default:
					drained = true
				}
			}
			for _, x := range all {
				if x == winner {
					continue
				}
				if !x.done {
					x.cancel(errDiscarded)
					x.finish(AttemptCancelled, false)
					// Still waiting when another answer won: it took at
					// least this long, which keeps slow answers in the
					// percentile the hedge delay follows.
					p.observeCancelled(rt, x)
				}
				if x.hedge {
					outcome := telemetry.HedgeLost
					if !x.done {
						outcome = telemetry.HedgeCancelled
					}
					p.resMet.Hedge(r.Context(), rt.Name, outcome)
				}
			}
			if winner.hedge {
				p.resMet.Hedge(r.Context(), rt.Name, telemetry.HedgeWon)
			}
			return winner
		}
	}
}

// testHookRaceResult, when set by a test, runs after the race received a
// result and before it decides, with the number of results still buffered.
var testHookRaceResult func(buffered func() int)

// observeAttempt feeds the hedge delay of a hedged route with an attempt's
// time to response headers. Only attempts that got headers count (and
// cancelled losers, with the time they waited): the percentile then tracks
// the upstream's answers on this route, not 429s, breaker refusals, fault
// delays or sibling routes that share the path prefix.
// a must have finished (its result was received); a transport error says
// nothing about answer latency and is skipped.
func (p *Proxy) observeAttempt(rt *Route, a *attempt, d time.Duration) {
	if a.err == nil {
		p.recordLatency(rt, a.resp.StatusCode, d)
	}
}

// recordLatency records one sample for a hedged route, unless a reload has
// removed the route meanwhile: the reload forgets removed routes under the
// write lock, so a late attempt cannot bring a forgotten entry back.
func (p *Proxy) recordLatency(rt *Route, status int, d time.Duration) {
	if rt.res.hedgeBudget == nil || p.upstreamLatency == nil {
		return
	}
	p.latencyMu.RLock()
	defer p.latencyMu.RUnlock()
	if p.table.Load().hasID(rt.ID()) {
		p.upstreamLatency.Record(rt.ID(), status, d)
	}
}

// observeCancelled records an attempt still in flight when another won,
// with the time it had waited (a lower bound of its latency). It does not
// touch the attempt's result, which its goroutine may be writing.
func (p *Proxy) observeCancelled(rt *Route, a *attempt) {
	p.recordLatency(rt, 0, time.Since(a.start))
}

// answered reports whether an attempt's result ends the race: response
// headers whose status the route does not retry on.
func (rs *resilience) answered(a *attempt) bool {
	return a.err == nil && !rs.retryStatus(a.resp.StatusCode)
}

func (rs *resilience) retryStatus(code int) bool {
	return rs.retryBudget != nil && code >= 500 && code <= 599 && rs.statuses[code-500]
}

// retryReason returns why the attempt may be retried (connect_error or a
// status code), or "" when it may not: a failed exchange counts as the
// status the proxy would answer with (502, or 504 for a timeout).
func (rs *resilience) retryReason(a *attempt) string {
	if rs.retryBudget == nil {
		return ""
	}
	if a.err != nil {
		if rs.connect && isConnectError(a.err) {
			return config.RetryConnectError
		}
		if code := upstreamStatus(a.ctx, a.err); rs.retryStatus(code) {
			return strconv.Itoa(code)
		}
		return ""
	}
	if rs.retryStatus(a.resp.StatusCode) {
		return strconv.Itoa(a.resp.StatusCode)
	}
	return ""
}

// isConnectError reports a failure to establish the upstream connection:
// the request never left the proxy.
func isConnectError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// backoffFor returns the pause before retry n (1 for the first retry):
// exponential from the route's base, capped at max(base, 1s), with half of
// it jittered so that clients retrying together spread out.
func (rs *resilience) backoffFor(n int) time.Duration {
	d := rs.backoff << min(n-1, 10)
	if limit := max(rs.backoff, time.Second); d > limit || d <= 0 {
		d = limit
	}
	half := int64(d / 2)
	return time.Duration(half + rand.Int64N(half+1)) //nolint:gosec // jitter, not security
}

// hedgeDelay returns the wait before a hedged copy: the fixed delay, or the
// percentile of the route's upstream time to headers (see observeAttempt)
// over the last hedgeWindow clamped to
// [min_delay, max_delay], re-read at most once per hedgeRefresh. max_delay
// stands in while there are fewer than hedgeMinSamples samples or no source.
func (rs *resilience) hedgeDelay(src LatencySource, route string) time.Duration {
	h := rs.hedge
	if h.Fixed > 0 {
		return h.Fixed
	}
	now := time.Now().UnixNano()
	at := rs.delayAt.Load()
	if at != 0 && now-at < int64(hedgeRefresh) || !rs.delayAt.CompareAndSwap(at, now) {
		if d := rs.delayNs.Load(); d > 0 {
			return time.Duration(d)
		}
		return h.MaxDelay
	}
	d := h.MaxDelay
	if src != nil {
		if q, n := src.Quantile(route, hedgeWindow, h.Quantile); n >= hedgeMinSamples {
			d = min(max(q, h.MinDelay), h.MaxDelay)
		}
	}
	rs.delayNs.Store(int64(d))
	return d
}

// sleepCtx waits for d and reports whether ctx was still live at the end.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
