package proxy

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// hopHeaders are connection-specific and never forwarded (RFC 9110 section 7.6.1).
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// errUpstreamTimeout is the cancellation cause when a route's upstream timeout fires.
var errUpstreamTimeout = errors.New("upstream timeout")

// errNoUpstream is recorded when the matched route has no usable endpoint.
var errNoUpstream = errors.New("no upstream")

// NewTransport returns the pooled upstream transport: HTTP/1.1 keep-alive with
// a deep idle pool per host, bounded dial and TLS handshakes, and a hard
// ceiling on the wait for response headers (routes set tighter limits).
// Compression is left to the endpoints: the proxy passes Accept-Encoding and
// encoded bodies through untouched.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          2048,
		MaxIdleConnsPerHost:   512,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		// The response headers are held in memory (and captured): 1 MiB,
		// not the 10 MiB default.
		MaxResponseHeaderBytes: 1 << 20,
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		WriteBufferSize:        32 << 10,
		ReadBufferSize:         32 << 10,
	}
}

var copyBufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// forward is the last stage: it sends the request to the next endpoint of the
// matched route and streams the response back. Routes with retry or hedge
// rules take forwardResilient for the requests those rules can apply to.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	rt := RouteFrom(r.Context())
	if rt != nil && rt.res != nil && rt.Pool != nil {
		if pl := rt.res.plan(r); (pl.retry || pl.hedge) && (!pl.body || p.reserveReplay(r.ContentLength)) {
			if pl.body {
				defer p.replayBytes.Add(-r.ContentLength)
			}
			p.forwardResilient(w, r, rt, pl)
			return
		}
	}
	var target *url.URL
	if rt != nil && rt.Pool != nil {
		target = rt.Pool.Next()
	}
	ex := exchangeFrom(r.Context())
	if target == nil {
		ex.setError(errNoUpstream)
		http.Error(w, "no upstream", http.StatusBadGateway)
		return
	}
	if ex != nil {
		ex.target = target
	}

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	upgrade := upgradeType(r.Header)
	out := outbound(ctx, r, target, outboundHeader(r, upgrade))

	// The header timer measures upstream inactivity: it is restarted by every
	// read of the request body, so a slow upload is not mistaken for a slow
	// upstream, and after the last read it bounds the wait for the headers.
	ht := newHeaderTimer(rt.Timeout, func() { cancel(errUpstreamTimeout) })
	var body *clientBody
	switch {
	case r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0:
		out.Body = nil
	default:
		// Full duplex: an upstream may answer before it has read the whole
		// body. Without it, net/http drains and closes the client's body as
		// soon as the response headers go out, under the transport that is
		// still streaming it upstream: the upload is cut and the transport
		// drops the upstream connection, cutting the response too.
		//
		// Full duplex also means net/http no longer drains the body before
		// the response: a response that starts while the upload is still
		// streaming closes the connection (keepsBody), or the rest of the
		// body would be read as the next request, and the body is released
		// before the handler returns.
		_ = http.NewResponseController(w).EnableFullDuplex()
		body = newClientBody(w, r.Body, rt.BodyTimeout, ht.restart)
		out.Body = body
		defer body.release(w)
	}

	span := p.startClientSpan(r.Context(), rt, out, 1, false)
	ht.start()
	resp, err := p.transport.RoundTrip(out)
	if fired := ht.stop(); fired && err == nil {
		// The timeout fired as the headers arrived; the body is already cancelled.
		_ = resp.Body.Close()
		resp, err = nil, errUpstreamTimeout
	}
	if span != nil {
		// The client span ends once the answer has been relayed (or the
		// tunnel closed), so it covers the response body too, and a body
		// that broke off marks it failed.
		defer func() { endClientSpan(span, ctx, resp, err, "") }()
	}
	if err != nil {
		p.upstreamError(ctx, w, r, body, target.Host, err)
		return
	}

	if resp.StatusCode == http.StatusSwitchingProtocols {
		p.tunnel(w, r, resp, upgrade)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	err = p.writeResponse(w, r, resp, ex, body)
}

// outboundHeader returns the header sent upstream: the client's header
// without hop-by-hop fields, plus the X-Forwarded-* fields.
func outboundHeader(r *http.Request, upgrade string) http.Header {
	h := r.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	removeHopHeaders(h) // also drops a refused Upgrade such as h2c
	if upgrade != "" {
		h.Set("Connection", "Upgrade")
		h.Set("Upgrade", upgrade)
	}
	// "TE: trailers" is the one hop-by-hop value that must reach the upstream.
	if headerHasToken(r.Header, "Te", "trailers") {
		h.Set("Te", "trailers")
	}
	if _, ok := h["User-Agent"]; !ok {
		h["User-Agent"] = []string{""} // keep the transport from adding its own
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if prior := h.Values("X-Forwarded-For"); len(prior) > 0 {
			ip = strings.Join(prior, ", ") + ", " + ip
		}
		h.Set("X-Forwarded-For", ip)
	}
	h.Set("X-Forwarded-Host", r.Host)
	if r.TLS != nil {
		h.Set("X-Forwarded-Proto", "https")
	} else {
		h.Set("X-Forwarded-Proto", "http")
	}
	return h
}

// outbound returns the request sent to target: a shallow copy of r with a
// fresh URL and the given header, the only parts that change. (Request.Clone
// would also deep-copy fields the proxy never touches, and this is the hot
// path.) The caller sets the body.
func outbound(ctx context.Context, r *http.Request, target *url.URL, h http.Header) *http.Request {
	out := r.WithContext(ctx)
	out.RequestURI = ""
	out.Close = false
	u := &url.URL{Scheme: target.Scheme, Host: target.Host, RawQuery: r.URL.RawQuery}
	u.Path, u.RawPath = joinURLPath(target, r.URL)
	out.URL = u
	out.Host = target.Host
	out.Header = h
	return out
}

// writeResponse relays the upstream response: headers without hop-by-hop
// fields and the proxy's own markers, the status, the body (streamed) and
// the trailers. body is the client's request body while it is still being
// streamed upstream (nil when there is none or it was read in advance). It
// returns the error when the upstream's body broke off, for the client span.
func (p *Proxy) writeResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, ex *exchange, body *clientBody) error {
	removeHopHeaders(resp.Header)
	stripProxyMarkers(resp.Header)
	h := w.Header()
	for k, vs := range resp.Header {
		h[k] = append(h[k], vs...)
	}
	// Announce trailers so the client knows to expect them after the body.
	for k := range resp.Trailer {
		h.Add("Trailer", k)
	}
	body.keepsBody(h)
	w.WriteHeader(resp.StatusCode)
	if err := copyResponse(w, resp); err != nil {
		ex.setError(err)
		if r.Context().Err() != nil {
			body.settle() // a stalled body cancels the context before timedOut is set
		}
		var cut cutError
		switch {
		// The status is already on its way: observe records the cut and
		// aborts the client connection once the other stages are done. A
		// failure of the client's own body (which makes the transport drop
		// the upstream connection) is the client's fault, not the upstream's;
		// a stalled body also cancels the request context, so it comes first.
		case body != nil && body.timedOut.Load():
			p.cutResponse(r, ex, err, http.StatusRequestTimeout)
			return nil
		case r.Context().Err() != nil:
			ex.markClientGone()
		case body != nil && body.failed.Load():
			p.cutResponse(r, ex, err, http.StatusBadRequest)
			return nil
		case errors.As(err, &cut):
			p.cutResponse(r, ex, err, http.StatusBadGateway)
			return err // no trailers: the body did not end
		default:
			p.log.WarnContext(r.Context(), "copy response", "err", err)
		}
	}
	// resp.Trailer is filled once the body has been read to EOF; values set
	// now under the announced keys are sent as trailers.
	for k, vs := range resp.Trailer {
		h[k] = vs
	}
	return nil
}

// cutResponse records a response that broke off after its status was relayed:
// status is what the request is recorded as (502 for the upstream's fault,
// 408 or 400, marked local, for the client's body).
func (p *Proxy) cutResponse(r *http.Request, ex *exchange, err error, status int) {
	if status != http.StatusBadGateway {
		ex.markLocal()
	}
	ex.markCut(status) // the server span records it (finishServerSpan)
	p.log.WarnContext(r.Context(), "response cut", "err", err, "recorded_status", status)
}

func (p *Proxy) upstreamError(ctx context.Context, w http.ResponseWriter, r *http.Request, body *clientBody, host string, err error) {
	exchangeFrom(r.Context()).setError(err)
	if r.Context().Err() != nil {
		body.settle() // a stalled body cancels the context before timedOut is set
	}
	body.keepsBody(w.Header())
	// Failures of the client's own body come first: a stalled body also
	// cancels the request context (the server treats the read deadline as a
	// dead connection), and neither case is the upstream's fault.
	if body != nil {
		switch {
		case body.timedOut.Load():
			p.log.WarnContext(r.Context(), "request body idle timeout", "upstream", host)
			exchangeFrom(r.Context()).markLocal() // the client's fault, not the upstream's
			w.Header().Set("Connection", "close")
			http.Error(w, http.StatusText(http.StatusRequestTimeout), http.StatusRequestTimeout)
			return
		case body.failed.Load() && r.Context().Err() == nil:
			p.log.InfoContext(r.Context(), "malformed request body", "err", err)
			exchangeFrom(r.Context()).markLocal() // the client's fault, not the upstream's
			w.Header().Set("Connection", "close")
			http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
			return
		}
	}
	if r.Context().Err() != nil {
		exchangeFrom(r.Context()).markClientGone()
		return // nothing to answer; observe records 499
	}
	status := upstreamStatus(ctx, err)
	p.log.WarnContext(r.Context(), "upstream error", "upstream", host, "status", status, "err", err)
	http.Error(w, http.StatusText(status), status)
}

// stripProxyMarkers removes the fault and attempt markers from an upstream
// response: they are the proxy's own, and an upstream's copy would make its
// answer look like an injected fault or a retried request.
func stripProxyMarkers(h http.Header) {
	h.Del(FaultHeader)
	h.Del(AttemptsHeader)
}

// reserveReplay accounts n bytes of request body to be buffered for
// retries, within MaxReplayBuffered; false means it does not fit and the
// body must be streamed. The caller gives the bytes back when done.
func (p *Proxy) reserveReplay(n int64) bool {
	if p.replayBytes.Add(n) > MaxReplayBuffered {
		p.replayBytes.Add(-n)
		return false
	}
	return true
}

// upstreamStatus is the status the proxy answers with for a failed
// exchange: 504 when the upstream timed out, 502 otherwise. ctx is the
// exchange's context, whose cause tells a route timeout apart.
func upstreamStatus(ctx context.Context, err error) int {
	var ne net.Error
	switch {
	case errors.Is(err, errUpstreamTimeout) || errors.Is(context.Cause(ctx), errUpstreamTimeout):
		return http.StatusGatewayTimeout
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// copyResponse streams the upstream body to the client. Responses of unknown
// length (chunked) and event streams are flushed after every read so that
// each chunk reaches the client as soon as the upstream sends it; bodies of
// known length are copied through a pooled buffer and flushed by the server.
func copyResponse(w http.ResponseWriter, resp *http.Response) error {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	buf := *bp

	if !isStreaming(resp) {
		_, err := io.CopyBuffer(writerOnly{w}, upstreamBody{resp.Body}, buf)
		return err
	}
	rc := http.NewResponseController(w)
	_ = rc.Flush() // send the headers now: the first event may be a while away
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
				return ferr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return cutError{rerr}
		}
	}
}

// cutError is a failure to read the upstream body, as opposed to a failure to
// write to the client.
type cutError struct{ err error }

func (e cutError) Error() string { return "upstream response cut: " + e.err.Error() }
func (e cutError) Unwrap() error { return e.err }

// upstreamBody marks read errors of the upstream body as cutError.
type upstreamBody struct{ io.Reader }

func (b upstreamBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = cutError{err}
	}
	return n, err
}

// writerOnly hides any io.ReaderFrom on the writer so io.CopyBuffer uses the
// pooled buffer instead of allocating its own.
type writerOnly struct{ io.Writer }

func isStreaming(resp *http.Response) bool {
	if resp.ContentLength == -1 {
		return true
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(ct), "text/event-stream") {
		return false
	}
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "text/event-stream"
}

// clientBody wraps the client's request body on its way to the upstream. It
// enforces the body idle timeout through the connection's read deadline,
// re-armed after reads that make progress, and reports progress to the header
// timer. At EOF the deadline is cleared; net/http already clears it when the
// body ends, so this is defence in depth. What matters is that nothing re-arms
// it after EOF: a deadline left on the connection would cancel the request
// while the response is still streaming.
//
// EOF is sticky: once the body has ended, later reads return io.EOF without
// touching the client's body. The transport reads once more after a body of
// declared length, and net/http closes the request body as soon as the proxy
// writes the response headers; passing that read through would surface
// http.ErrBodyReadAfterClose, which makes the transport drop the upstream
// connection and cut the response short.
type clientBody struct {
	io.ReadCloser
	rc       *http.ResponseController
	idle     time.Duration
	armedAt  time.Time
	progress func()
	ended    atomic.Bool   // the body has been read to its end
	timedOut atomic.Bool   // the idle timeout expired
	failed   atomic.Bool   // any other read error (malformed framing, reset)
	closed   chan struct{} // closed by Close: the transport is done with the body
	once     sync.Once
	// reading is held for the length of every Read, so settle can wait for
	// a read under way to record how it ended (see settle).
	reading sync.Mutex
}

func newClientBody(w http.ResponseWriter, body io.ReadCloser, idle time.Duration, progress func()) *clientBody {
	b := &clientBody{ReadCloser: body, progress: progress, closed: make(chan struct{})}
	if idle > 0 {
		b.rc = http.NewResponseController(w)
		if b.rc.SetReadDeadline(time.Now().Add(idle)) == nil {
			b.idle, b.armedAt = idle, time.Now()
		}
	}
	return b
}

// Close closes the client's body and records that the transport let go.
func (b *clientBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { close(b.closed) })
	return err
}

// keepsBody sets Connection: close on a response that starts while the
// upload is still streaming: the rest of the body must never be read as the
// next request on the connection. A nil body is a no-op.
func (b *clientBody) keepsBody(h http.Header) {
	if b != nil && !b.ended.Load() {
		h.Set("Connection", "close")
	}
}

// releaseWait bounds how long the handler waits for the transport to let go
// of an upload that has not ended.
const releaseWait = time.Second

// release runs when forwarding is done. An upload that has not ended is
// still being read by the transport's writer: its pending read is cut by a
// read deadline in the past, and the handler waits (bounded) until the
// transport has closed the body, so that nothing reads the request after the
// handler returns. The connection is closed after the response (keepsBody).
func (b *clientBody) release(w http.ResponseWriter) {
	if b.ended.Load() {
		return
	}
	if http.NewResponseController(w).SetReadDeadline(time.Now()) != nil {
		return // not an HTTP/1 connection: no pending read to cut
	}
	t := time.NewTimer(releaseWait)
	defer t.Stop()
	select {
	case <-b.closed:
	case <-t.C:
	}
}

// testHookBodyReadError, when set by a test, runs after a read of the
// client's body failed and before the failure is recorded: it widens the
// window in which net/http has already cancelled the request context.
var testHookBodyReadError func()

// settle waits, at most releaseWait, until no read of the body is under
// way. A stalled read fails inside net/http, which cancels the request
// context before the error reaches Read and timedOut or failed is set: a
// caller that sees the context cancelled must settle before telling a
// stalled or malformed body from a client that left.
func (b *clientBody) settle() {
	if b == nil || b.ended.Load() {
		return
	}
	done := make(chan struct{})
	go func() {
		b.reading.Lock()
		b.reading.Unlock() //nolint:staticcheck // waiting for the read to end is the point
		close(done)
	}()
	t := time.NewTimer(releaseWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.reading.Lock()
	defer b.reading.Unlock()
	if b.ended.Load() {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	if err != nil && testHookBodyReadError != nil {
		testHookBodyReadError()
	}
	switch {
	case err == io.EOF:
		b.ended.Store(true)
		if b.idle > 0 {
			_ = b.rc.SetReadDeadline(time.Time{})
		}
	case err != nil:
		if isTimeout(err) {
			b.timedOut.Store(true)
		} else {
			b.failed.Store(true)
		}
	case n > 0 && b.idle > 0:
		// Re-arm at most every idle/4 so steady streams do not pay a deadline
		// update per read; the effective idle limit stays within [3/4, 1] of idle.
		if now := time.Now(); now.Sub(b.armedAt) >= b.idle/4 {
			_ = b.rc.SetReadDeadline(now.Add(b.idle))
			b.armedAt = now
		}
	}
	if n > 0 || err == io.EOF {
		b.progress()
	}
	return n, err
}

// headerTimer cancels the upstream exchange when no progress is seen for d
// before the response headers arrive. Restarts after stop are ignored, so a
// late body read can never re-arm it while the response is streaming.
type headerTimer struct {
	d       time.Duration
	fire    func()
	mu      sync.Mutex
	t       *time.Timer
	stopped bool
	fired   bool
}

func newHeaderTimer(d time.Duration, fire func()) *headerTimer {
	return &headerTimer{d: d, fire: fire}
}

func (h *headerTimer) start() {
	if h.d <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.stopped && h.t == nil {
		h.t = time.AfterFunc(h.d, h.expire)
	}
}

func (h *headerTimer) expire() {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.fired = true
	h.mu.Unlock()
	h.fire()
}

func (h *headerTimer) restart() {
	if h.d <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.t != nil && !h.stopped && !h.fired {
		h.t.Reset(h.d)
	}
}

// stop disarms the timer and reports whether it had already fired.
func (h *headerTimer) stop() bool {
	if h.d <= 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	if h.t != nil {
		h.t.Stop()
	}
	return h.fired
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

func removeHopHeaders(h http.Header) {
	for _, f := range h["Connection"] {
		for _, name := range strings.Split(f, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopHeaders {
		delete(h, name)
	}
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// upgradeType returns the requested protocol of an HTTP/1.1 Upgrade request,
// or "" when the request does not ask for one. h2c is never passed on: after
// a switch to cleartext HTTP/2 the client could reach any upstream path on
// that connection, bypassing route match and every stage of the chain.
func upgradeType(h http.Header) string {
	if !headerHasToken(h, "Connection", "upgrade") {
		return ""
	}
	if up := h.Get("Upgrade"); !headerHasToken(h, "Upgrade", "h2c") {
		return up
	}
	return ""
}

// joinURLPath joins the target and request paths in both decoded and escaped
// form, so encoded separators such as %2F survive forwarding.
func joinURLPath(target, req *url.URL) (path, rawPath string) {
	if target.RawPath == "" && req.RawPath == "" {
		return joinPath(target.Path, req.Path), ""
	}
	return joinPath(target.Path, req.Path), joinPath(target.EscapedPath(), req.EscapedPath())
}

func joinPath(base, path string) string {
	switch {
	case base == "" || base == "/":
		return path
	case strings.HasSuffix(base, "/") && strings.HasPrefix(path, "/"):
		return base + path[1:]
	case !strings.HasSuffix(base, "/") && !strings.HasPrefix(path, "/"):
		return base + "/" + path
	default:
		return base + path
	}
}
