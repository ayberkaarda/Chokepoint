package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// WebSocket tuning.
const (
	// sendBuffer is how many frames may wait for one client; a client that
	// falls further behind is dropped instead of slowing the others down.
	sendBuffer = 2
	// writeTimeout bounds writing one frame to one client.
	writeTimeout = 5 * time.Second
)

// Frame is the message pushed on /ws once per interval.
type Frame struct {
	Type         string       `json:"type"` // always "stats"
	Time         time.Time    `json:"time"`
	RulesVersion int          `json:"rules_version"`
	Routes       []RouteFrame `json:"routes"`
	// Runs lists the load runs in progress; absent when there are none.
	Runs []loadgen.Progress `json:"runs,omitempty"`
}

// RouteFrame holds one route's statistics over the last complete second and
// the last minute of complete seconds (see stats.Engine.Snapshot).
type RouteFrame struct {
	Route  string         `json:"route"`
	Second stats.Snapshot `json:"second"`
	Minute stats.Snapshot `json:"minute"`
}

// frame builds and encodes the current frame once for all clients.
func (a *API) frame() ([]byte, error) {
	routes := a.liveRoutes()
	f := Frame{
		Type: "stats", Time: time.Now().UTC(), RulesVersion: a.store.Current().Number,
		Routes: make([]RouteFrame, 0, len(routes)),
	}
	for _, name := range routes {
		f.Routes = append(f.Routes, RouteFrame{
			Route:  name,
			Second: a.stats.Snapshot(name, time.Second),
			Minute: a.stats.Snapshot(name, time.Minute),
		})
	}
	if a.opts.Loadgen != nil {
		if runs := a.opts.Loadgen.Active(); len(runs) > 0 {
			f.Runs = runs
		}
	}
	return json.Marshal(f)
}

// serveWS upgrades the request and streams frames until the client leaves,
// falls behind, or the server shuts down. Messages from the client are not
// expected; a data message closes the connection.
func (a *API) serveWS(w http.ResponseWriter, r *http.Request) {
	cl, err := a.hub.join()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer a.hub.leave(cl)

	// The origin was checked by guard (host name patterns, see
	// originAllowed); the library's own check would also demand the port.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return // Accept has answered the request
	}
	defer func() { _ = c.CloseNow() }()
	ctx := c.CloseRead(r.Context())

	if msg, err := a.frame(); err == nil {
		cl.offer(msg)
	}
	a.hub.start(cl)
	for {
		select {
		case <-ctx.Done():
			return // the client closed the connection or sent a data message
		case reason := <-cl.kicked:
			// 1008 for a slow client, 1001 on shutdown. The close handshake is
			// bounded by the library (a few seconds for a stuck peer) and only
			// holds this client's goroutine, never the broadcaster.
			_ = c.Close(reason.code, reason.text)
			return
		case msg := <-cl.send:
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.Write(wctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

type kick struct {
	code websocket.StatusCode
	text string
}

type client struct {
	send   chan []byte
	kicked chan kick // buffered, receives at most one value
	once   sync.Once
}

// offer queues msg without blocking and reports whether there was room.
func (c *client) offer(msg []byte) bool {
	select {
	case c.send <- msg:
		return true
	default:
		return false
	}
}

func (c *client) kick(k kick) { c.once.Do(func() { c.kicked <- k }) }

// hub tracks WebSocket clients and runs one broadcaster while any are
// connected: it encodes a frame per tick and hands it to every client without
// blocking.
type hub struct {
	max      int
	interval time.Duration
	frame    func() ([]byte, error)
	log      *slog.Logger

	mu      sync.Mutex
	clients map[*client]bool // true once the client receives broadcasts
	stop    chan struct{}    // closes the running broadcaster; nil when none
	closed  bool
	wg      sync.WaitGroup // client handlers and the broadcaster
}

func newHub(maxClients int, interval time.Duration, frame func() ([]byte, error), log *slog.Logger) *hub {
	return &hub{max: maxClients, interval: interval, frame: frame, log: log, clients: map[*client]bool{}}
}

var (
	errTooManyClients = errors.New("too many WebSocket clients")
	errShuttingDown   = errors.New("shutting down")
)

// join reserves a client slot before the upgrade.
func (h *hub) join() (*client, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.closed:
		return nil, errShuttingDown
	case len(h.clients) >= h.max:
		return nil, errTooManyClients
	}
	cl := &client{send: make(chan []byte, sendBuffer), kicked: make(chan kick, 1)}
	h.clients[cl] = false
	h.wg.Add(1)
	return cl, nil
}

// start makes cl receive broadcasts, starting the broadcaster if needed.
func (h *hub) start(cl *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[cl]; !ok {
		return
	}
	h.clients[cl] = true
	if h.closed {
		cl.kick(kick{websocket.StatusGoingAway, "server shutting down"})
		return
	}
	if h.stop == nil {
		h.stop = make(chan struct{})
		h.wg.Add(1)
		go h.broadcast(h.stop)
	}
}

func (h *hub) leave(cl *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, cl)
	if len(h.clients) == 0 && h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
	h.wg.Done()
}

// nextTick returns the delay until the next interval boundary plus a small
// offset, so that with a one-second interval each frame is built just after
// a second ends and reports that second.
func nextTick(now time.Time, interval time.Duration) time.Duration {
	offset := min(50*time.Millisecond, interval/10)
	return now.Truncate(interval).Add(interval + offset).Sub(now)
}

func (h *hub) broadcast(stop chan struct{}) {
	defer h.wg.Done()
	t := time.NewTimer(nextTick(time.Now(), h.interval))
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			t.Reset(nextTick(time.Now(), h.interval))
		}
		msg, err := h.frame()
		if err != nil {
			h.log.Warn("stats frame", "err", err)
			continue
		}
		h.mu.Lock()
		for cl, live := range h.clients {
			if live && !cl.offer(msg) {
				cl.kick(kick{websocket.StatusPolicyViolation, "client too slow"})
			}
		}
		h.mu.Unlock()
	}
}

// shutdown refuses new clients, asks the connected ones to go away and waits
// for their handlers (and the broadcaster) until ctx ends.
func (h *hub) shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	for cl, live := range h.clients {
		if live {
			cl.kick(kick{websocket.StatusGoingAway, "server shutting down"})
		}
	}
	h.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
