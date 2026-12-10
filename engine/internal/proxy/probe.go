package proxy

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// Read-ahead budgets for request bodies that BufferBody holds in memory: per
// route (a BodyBudget) and across the process. Both count bytes actually
// received, not announced lengths, so clients that announce a body and
// trickle it hold almost nothing.
const (
	MaxProbeBuffered      = 8 << 20
	MaxProbeBufferedTotal = 64 << 20
)

var probeBufferedTotal atomic.Int64

// BodyBudget bounds the request bytes one route holds in read-ahead buffers.
type BodyBudget struct {
	used  atomic.Int64
	limit int64
}

// NewBodyBudget returns a budget of limit bytes (MaxProbeBuffered if limit is
// not positive).
func NewBodyBudget(limit int64) *BodyBudget {
	if limit <= 0 {
		limit = MaxProbeBuffered
	}
	return &BodyBudget{limit: limit}
}

func (b *BodyBudget) take(n int64) bool {
	if b.used.Add(n) > b.limit {
		b.used.Add(-n)
		return false
	}
	if probeBufferedTotal.Add(n) > MaxProbeBufferedTotal {
		probeBufferedTotal.Add(-n)
		b.used.Add(-n)
		return false
	}
	return true
}

func (b *BodyBudget) give(n int64) {
	if n > 0 {
		b.used.Add(-n)
		probeBufferedTotal.Add(-n)
	}
}

// BodyState is the result of BufferBody.
type BodyState int

// BufferBody results.
const (
	// BodyNone: the request has no body; it was left as it is.
	BodyNone BodyState = iota
	// BodyBuffered: the body was read in full and the returned request
	// carries it from memory.
	BodyBuffered
	// BodyStreamed: the body is of unknown length, larger than
	// MaxReplayBody, or did not fit in the budget; it streams as usual
	// (bytes already read are put back in front of the rest).
	BodyStreamed
	// BodyFailed: reading the body failed (idle timeout, malformed framing
	// or the client left); the answer, if any, has been written and the
	// request must not be forwarded.
	BodyFailed
)

// readChunk is how much BufferBody reads at a time; bytes are charged to the
// budget once received.
const readChunk = 4 << 10

// BufferBody reads the body of r in full, under the route's body idle
// timeout, when it has a known length of at most MaxReplayBody and the bytes
// fit in budget as they arrive. It returns the request to pass on and a
// release function the caller must call once the request is done. A body
// that stalls is answered 408 and a malformed one 400, as the forwarding
// step does, and both count as the proxy's own refusals.
func BufferBody(w http.ResponseWriter, r *http.Request, budget *BodyBudget) (*http.Request, func(), BodyState) {
	noop := func() {}
	switch {
	case r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0:
		return r, noop, BodyNone
	case r.ContentLength < 0 || r.ContentLength > MaxReplayBody:
		return r, noop, BodyStreamed
	}
	if budget == nil {
		budget = NewBodyBudget(0)
	}
	n := int(r.ContentLength)
	idle := DefaultBodyTimeout
	if rt := RouteFrom(r.Context()); rt != nil {
		idle = rt.BodyTimeout
	}
	body := newClientBody(w, r.Body, idle, func() {})
	var held int64
	release := func() { budget.give(held) }
	buf := make([]byte, 0, min(n, readChunk))
	var tmp [readChunk]byte
	var err error
	for len(buf) < n && err == nil {
		var m int
		m, err = body.Read(tmp[:min(n-len(buf), readChunk)])
		if m == 0 {
			continue
		}
		if !budget.take(int64(m)) {
			// Over budget: stream the request, the bytes read so far first.
			buf = append(buf, tmp[:m]...)
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			out := r.WithContext(r.Context())
			out.Body = readCloser{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}
			return out, release, BodyStreamed
		}
		held += int64(m)
		buf = append(buf, tmp[:m]...)
	}
	if err == nil {
		// net/http enforces the announced length; the read after it reaches
		// EOF, which also clears the idle deadline.
		if _, rerr := body.Read(tmp[:1]); !errors.Is(rerr, io.EOF) {
			err = rerr
		}
	} else if errors.Is(err, io.EOF) && len(buf) == n {
		err = nil
	}
	if err != nil {
		release()
		ex := exchangeFrom(r.Context())
		switch {
		case body.timedOut.Load():
			ex.markLocal()
			w.Header().Set("Connection", "close")
			http.Error(w, http.StatusText(http.StatusRequestTimeout), http.StatusRequestTimeout)
		case r.Context().Err() != nil:
			ex.markClientGone()
		default:
			ex.markLocal()
			w.Header().Set("Connection", "close")
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		}
		return r, noop, BodyFailed
	}
	out := r.WithContext(r.Context())
	out.Header = r.Header.Clone()
	out.Header.Del("Expect") // the body is already here
	out.Body = io.NopCloser(bytes.NewReader(buf))
	return out, release, BodyBuffered
}

type readCloser struct {
	io.Reader
	io.Closer
}
