package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
)

// CaptureSink stores finished exchanges; *capture.Store implements it.
type CaptureSink interface {
	Add(e capture.Entry) string
}

// Capture returns the capture stage. It wraps the fault stage and forwarding
// (an injected answer is recorded like an upstream one, a drop with
// StatusDropped): request and
// response bodies are teed into buffers that keep the first bodyLimit bytes
// and count the rest, so streaming is unchanged (every write and flush goes
// straight through). When forwarding is done the exchange is handed to sink:
// method, path, headers, bodies, status, duration, route, upstream name
// and error. An upgraded connection (WebSocket) becomes one entry, recorded
// when the 101 has been relayed; the tunnelled bytes are not recorded.
func Capture(sink CaptureSink, bodyLimit int) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ex := exchangeFrom(r.Context())
			if ex == nil {
				ex = &exchange{}
				r = r.WithContext(context.WithValue(r.Context(), exchangeKey{}, ex))
			}

			reqBuf := capture.NewCapBuffer(bodyLimit)
			var tee *teeBody
			if r.Body != nil && r.Body != http.NoBody {
				tee = &teeBody{ReadCloser: r.Body, buf: reqBuf}
				r.Body = tee
				if r.ContentLength > 0 {
					reqBuf.Grow(int(min(r.ContentLength, int64(bodyLimit))))
				}
			}
			cw := &captureWriter{ResponseWriter: w, buf: capture.NewCapBuffer(bodyLimit)}
			rp := replayFrom(r.Context())
			recorded := false
			record := func(status int, respHeader http.Header) {
				recorded = true
				// The transport may still be reading the request body (an
				// upstream can answer before it has read it all): seal the
				// buffer so the snapshot is consistent, and count a body that
				// did not reach its end as truncated, so it is never replayed
				// as if it were whole.
				reqBody, reqSize, reqCut := reqBuf.Seal()
				if tee != nil && !tee.eof.Load() {
					reqCut = true
				}
				respBody, respSize, respCut := cw.buf.Seal()
				e := capture.Entry{
					Time:          start,
					Method:        r.Method,
					Host:          r.Host,
					Path:          r.URL.EscapedPath(),
					Query:         r.URL.RawQuery,
					ReqHeader:     r.Header, // Add stores a redacted copy
					ReqBody:       reqBody,
					ReqTruncated:  reqCut,
					ReqSize:       reqSize,
					Status:        status,
					RespHeader:    respHeader,
					RespBody:      respBody,
					RespTruncated: respCut,
					RespSize:      respSize,
					Duration:      time.Since(start),
					Route:         UnmatchedRoute,
					Upstream:      upstreamLabel(ex),
					Attempts:      ex.attempts,
				}
				if ex.route != nil {
					e.Route = ex.route.Name
				}
				if ex.err != nil {
					e.Error = ex.err.Error()
				}
				if len(ex.faults) > 0 {
					e.Fault = strings.Join(ex.faults, ",")
				}
				// Only a trace that is recorded: an unsampled one (the client
				// may send any trace ID with the sampled flag off) exists
				// nowhere to link to.
				if s := trace.SpanFromContext(r.Context()); s.IsRecording() {
					e.TraceID = s.SpanContext().TraceID().String()
				}
				if rp != nil {
					e.ReplayOf = rp.Of
				}
				id := sink.Add(e)
				if rp != nil {
					rp.ID = id
				}
			}
			// A protocol switch is recorded as soon as the 101 has been
			// relayed, with the time to upgrade as its duration; the tunnel
			// that follows is neither recorded nor timed.
			ex.onSwitch = func(h http.Header) { record(http.StatusSwitchingProtocols, h) }

			next.ServeHTTP(cw, r)
			if recorded {
				return
			}
			status := cw.code
			switch {
			case ex.upgraded: // the 101 could not be relayed
				status = http.StatusSwitchingProtocols
			case ex.dropped:
				status = StatusDropped
			case ex.clientGone, status == 0 && errors.Is(r.Context().Err(), context.Canceled):
				status = StatusClientClosedRequest
			case ex.cut != 0: // the response broke off mid-stream
				status = ex.cut
			case status == 0:
				status = http.StatusOK
			}
			record(status, w.Header())
		})
	}
}

// upstreamLabel names the upstream an exchange went to: the upstream's name
// from the rules, or, for a route with a literal URL, the endpoint's scheme
// and host (never its user information).
func upstreamLabel(ex *exchange) string {
	if ex.route != nil && ex.route.Pool != nil {
		if name := ex.route.Pool.Name(); !strings.Contains(name, "://") {
			return name
		}
	}
	if t := ex.target; t != nil {
		return t.Scheme + "://" + t.Host
	}
	return ""
}

// Replay marks a request as the replay of a captured one; see WithReplay.
type Replay struct {
	// Of is the ID of the entry being replayed.
	Of string
	// ID is the ID of the new entry, set by the capture stage when it records
	// the replay (it stays empty when an earlier stage refused the request).
	ID string
	// Route is the label of the route the replay matched, set when the
	// request is done (UnmatchedRoute when none did).
	Route string
}

type replayKey struct{}

// WithReplay returns a context that marks a request as a replay of the
// entry with ID of. The capture stage records the replay with ReplayOf set
// and fills in the returned Replay's ID once the request is done.
func WithReplay(ctx context.Context, of string) (context.Context, *Replay) {
	rp := &Replay{Of: of}
	return context.WithValue(ctx, replayKey{}, rp), rp
}

func replayFrom(ctx context.Context) *Replay {
	rp, _ := ctx.Value(replayKey{}).(*Replay)
	return rp
}

// teeBody copies what the forwarding loop reads from the client's body. It
// may be read by the transport's writer after the handler has moved on, so
// the buffer is safe for concurrent use and eof is atomic.
type teeBody struct {
	io.ReadCloser
	buf *capture.CapBuffer
	eof atomic.Bool // the body was read to its end
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		_, _ = t.buf.Write(p[:n])
	}
	if errors.Is(err, io.EOF) {
		t.eof.Store(true)
	}
	return n, err
}

// captureWriter copies the response body and its status; flushes, deadlines
// and hijacking reach the real writer through Unwrap.
type captureWriter struct {
	http.ResponseWriter
	code int
	buf  *capture.CapBuffer
}

func (w *captureWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
		// A body of announced length is copied into one allocation.
		if n, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil && n > 0 {
			w.buf.Grow(int(min(n, 1<<31-1)))
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *captureWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		_, _ = w.buf.Write(b[:n])
	}
	return n, err
}

func (w *captureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
