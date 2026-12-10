package proxy

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
)

// MaxProbeBuffered bounds the request bodies read ahead at once by
// BufferBody across the process, so that many small uploads during a
// half-open period cannot hold unbounded memory.
const MaxProbeBuffered = 16 << 20

var probeBuffered atomic.Int64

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
	// MaxReplayBody, or does not fit in MaxProbeBuffered; it was not read.
	BodyStreamed
	// BodyFailed: reading the body failed (idle timeout, malformed framing
	// or the client left); the answer, if any, has been written and the
	// request must not be forwarded.
	BodyFailed
)

// BufferBody reads the body of r in full, under the route's body idle
// timeout, when it has a known length of at most MaxReplayBody and fits in
// MaxProbeBuffered. It returns the request to pass on and a release
// function the caller must call once the request is done. A body that
// stalls is answered 408 and a malformed one 400, as the forwarding step
// does, and both count as the proxy's own refusals.
func BufferBody(w http.ResponseWriter, r *http.Request) (*http.Request, func(), BodyState) {
	noop := func() {}
	switch {
	case r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0:
		return r, noop, BodyNone
	case r.ContentLength < 0 || r.ContentLength > MaxReplayBody:
		return r, noop, BodyStreamed
	}
	n := r.ContentLength
	if probeBuffered.Add(n) > MaxProbeBuffered {
		probeBuffered.Add(-n)
		return r, noop, BodyStreamed
	}
	release := func() { probeBuffered.Add(-n) }
	var idle = DefaultBodyTimeout
	if rt := RouteFrom(r.Context()); rt != nil {
		idle = rt.BodyTimeout
	}
	body := newClientBody(w, r.Body, idle, func() {})
	b := make([]byte, n)
	_, err := io.ReadFull(body, b)
	if err == nil {
		// net/http enforces the announced length; the read after it reaches
		// EOF, which also clears the idle deadline.
		var one [1]byte
		if _, rerr := body.Read(one[:]); !errors.Is(rerr, io.EOF) {
			err = rerr
		}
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
	out.Body = io.NopCloser(bytes.NewReader(b))
	return out, release, BodyBuffered
}
