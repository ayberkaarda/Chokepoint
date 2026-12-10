package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// errBadSwitch is recorded when the upstream's 101 does not match the request.
var errBadSwitch = errors.New("bad protocol switch from upstream")

// tunnel completes an HTTP/1.1 protocol switch (e.g. WebSocket): it hijacks
// the client connection, relays the upstream's 101 response and then copies
// bytes in both directions until either side closes. It blocks until the
// tunnel is gone, so the request stays in flight for its whole life.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request, resp *http.Response, reqType string) {
	respType := upgradeType(resp.Header)
	backConn, ok := resp.Body.(io.ReadWriteCloser)
	if reqType == "" || !strings.EqualFold(reqType, respType) || !ok {
		_ = resp.Body.Close()
		p.log.WarnContext(r.Context(), "bad protocol switch", "requested", reqType, "got", respType)
		exchangeFrom(r.Context()).setError(errBadSwitch)
		http.Error(w, "bad protocol switch from upstream", http.StatusBadGateway)
		return
	}
	defer func() { _ = backConn.Close() }()

	// Reserve the tunnel while the request is still tracked by http.Server, so
	// a drain that starts after Shutdown has returned always sees it.
	if !p.tunnels.reserve() {
		exchangeFrom(r.Context()).markLocal()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	defer p.tunnels.release()

	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		p.log.WarnContext(r.Context(), "hijack for upgrade", "err", err)
		exchangeFrom(r.Context()).markLocal()
		http.Error(w, "upgrade not supported", http.StatusInternalServerError)
		return
	}
	defer func() { _ = conn.Close() }()
	if !p.tunnels.attach(conn, backConn) {
		return // drain already force-closed the tunnels; the client sees a reset
	}
	defer p.tunnels.detach(conn)
	if ex := exchangeFrom(r.Context()); ex != nil {
		ex.upgraded = true
	}
	// Body and header deadlines belong to the HTTP exchange, not the tunnel.
	_ = conn.SetDeadline(time.Time{})

	removeHopHeaders(resp.Header)
	stripProxyMarkers(resp.Header)
	resp.Header.Set("Connection", "Upgrade")
	resp.Header.Set("Upgrade", respType)

	resp.Body = nil // Write sends the status line and headers only
	if err := resp.Write(brw); err != nil {
		return
	}
	if err := brw.Flush(); err != nil {
		return
	}
	if ex := exchangeFrom(r.Context()); ex != nil && ex.onSwitch != nil {
		ex.onSwitch(resp.Header)
	}

	done := make(chan struct{}, 2)
	go spliceCopy(done, backConn, brw.Reader) // client → upstream, buffered bytes first
	go spliceCopy(done, conn, backConn)       // upstream → client
	<-done
	// One direction ended: close both ends so the other copy returns too.
	// Half-close is not offered: the upstream side of a 101 response is not a
	// raw TCP connection, so CloseWrite is unavailable there.
	_ = conn.Close()
	_ = backConn.Close()
	<-done
}

// spliceCopy copies until src or dst fails; either way the tunnel is over,
// so the error itself carries no information and done is signalled.
func spliceCopy(done chan<- struct{}, dst io.Writer, src io.Reader) {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	_, _ = io.CopyBuffer(writerOnly{dst}, readerOnly{src}, *bp)
	done <- struct{}{}
}

// readerOnly hides io.WriterTo so the pooled buffer is used.
type readerOnly struct{ io.Reader }

// tunnels tracks upgraded connections, which http.Server.Shutdown neither
// waits for nor closes. Once a drain has started the proxy refuses new
// upgrades (503) for the rest of its life: a Proxy drains once, at shutdown.
type tunnels struct {
	mu       sync.Mutex
	n        int                    // reserved tunnels, attached or not
	conns    map[net.Conn]io.Closer // attached: client conn → upstream conn
	changed  chan struct{}          // closed and replaced whenever n shrinks
	draining bool
	forced   bool
}

func (t *tunnels) reserve() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.draining {
		return false
	}
	t.n++
	return true
}

func (t *tunnels) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	if t.changed != nil {
		close(t.changed)
		t.changed = nil
	}
}

func (t *tunnels) attach(c net.Conn, back io.Closer) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.forced {
		return false
	}
	if t.conns == nil {
		t.conns = map[net.Conn]io.Closer{}
	}
	t.conns[c] = back
	return true
}

func (t *tunnels) detach(c net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.conns, c)
}

// wait returns a channel that is closed on the next release, or nil when no
// tunnel is reserved.
func (t *tunnels) wait() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.n == 0 {
		return nil
	}
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	return t.changed
}

// drain refuses new tunnels, waits for the open ones until ctx ends, then
// closes the rest and waits for their handlers to return.
func (t *tunnels) drain(ctx context.Context) error {
	t.mu.Lock()
	t.draining = true
	t.mu.Unlock()
	for {
		ch := t.wait()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			t.closeAll()
			for ch := t.wait(); ch != nil; ch = t.wait() {
				<-ch
			}
			return ctx.Err()
		}
	}
}

func (t *tunnels) closeAll() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forced = true
	for c, back := range t.conns {
		_ = c.Close()
		_ = back.Close()
	}
}
