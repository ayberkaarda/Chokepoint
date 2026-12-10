package loadgen

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
)

// ErrBusy is returned by Start when Limits.MaxRuns runs are already active.
var ErrBusy = errors.New("the maximum number of load runs is already running")

// ErrClosed is returned by Start after Close.
var ErrClosed = errors.New("the load generator is shutting down")

// Options configure a Manager.
type Options struct {
	// Self is the data-plane address (host:port) of this proxy. Runs without
	// a target always connect there, whatever the URL says.
	Self string
	// Targets lists other base URLs a scenario may name (normalised by
	// NormalizeTargets). Empty means this proxy only.
	Targets []string
	Limits  Limits
	// Tracer, when set, traces every run (a span per run) and a sample of
	// its requests (see TracedPerSecond), sending their traceparent to the
	// target. Nil traces nothing.
	Tracer trace.TracerProvider
}

// Manager starts, tracks and keeps load runs. All methods are safe for
// concurrent use.
type Manager struct {
	self    string
	tracer  trace.TracerProvider
	targets []string
	lim     Limits

	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	runs   map[string]*Run
	order  []string // ids, oldest first
	closed bool
	wg     sync.WaitGroup
}

// NewManager returns a manager for the given data-plane address.
func NewManager(opts Options) (*Manager, error) {
	if _, _, err := net.SplitHostPort(opts.Self); err != nil {
		return nil, fmt.Errorf("loadgen: self address %q: %w", opts.Self, err)
	}
	if opts.Limits.MaxDuration > MaxDurationCeiling {
		return nil, fmt.Errorf("loadgen: the maximum run duration %s is above the ceiling of %s", opts.Limits.MaxDuration, MaxDurationCeiling)
	}
	targets, err := NormalizeTargets(opts.Targets)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		self: opts.Self, targets: targets, lim: opts.Limits.withDefaults(), tracer: opts.Tracer,
		ctx: ctx, cancel: cancel, runs: map[string]*Run{},
	}, nil
}

// SelfAddr turns a listen address into one this process can dial: an
// unspecified or empty host becomes loopback.
func SelfAddr(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	switch ip := net.ParseIP(host); {
	case host == "" || ip != nil && ip.IsUnspecified() && ip.To4() != nil:
		host = "127.0.0.1"
	case ip != nil && ip.IsUnspecified():
		host = "::1"
	}
	return net.JoinHostPort(host, port), nil
}

// Limits returns the limits in force.
func (m *Manager) Limits() Limits { return m.lim }

// Start validates sc and starts a run. It returns a *ValidationError for a
// bad scenario, ErrBusy when too many runs are active and ErrClosed after
// Close.
func (m *Manager) Start(sc Scenario) (*Run, error) {
	c, err := compile(sc, m.lim, "http://"+m.self, m.targets)
	if err != nil {
		return nil, err
	}
	c.queueSize = m.lim.QueueSize
	c.maxRPS = m.lim.MaxRPS
	c.sc.Headers = redactHeaders(sc.Headers)
	c.sc.Stages = slices.Clone(sc.Stages)
	if sc.SLO != nil {
		s := *c.slo
		c.sc.SLO = &s
	}
	c.body = []byte(sc.Body)
	c.sc.Method, c.sc.Timeout = c.method, Duration(c.timeout)
	if c.sc.MaxInFlight == 0 {
		c.sc.MaxInFlight = c.maxInFlight
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.closed:
		return nil, ErrClosed
	case m.activeLocked() >= m.lim.MaxRuns:
		return nil, ErrBusy
	}
	id := newID()
	run := newRun(id, c, m.client(c), m.ctx)
	run.tr = newRunTracer(m.tracer, id, c)
	m.runs[run.id] = run
	m.order = append(m.order, run.id)
	m.trimLocked()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		run.execute(m.ended)
	}()
	return run, nil
}

// ended is called once by each run when it has finished (its Done channel
// is closed by then).
func (m *Manager) ended(*Run) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trimLocked()
}

// activeLocked counts the runs that have not finished.
func (m *Manager) activeLocked() int {
	n := 0
	for _, id := range m.order {
		select {
		case <-m.runs[id].done:
		default:
			n++
		}
	}
	return n
}

// trimLocked forgets the oldest finished runs beyond History.
func (m *Manager) trimLocked() {
	finished := len(m.order) - m.activeLocked()
	for i := 0; finished > m.lim.History && i < len(m.order); {
		r := m.runs[m.order[i]]
		select {
		case <-r.done:
			delete(m.runs, r.id)
			m.order = slices.Delete(m.order, i, i+1)
			finished--
		default:
			i++
		}
	}
}

// Get returns a run by id.
func (m *Manager) Get(id string) (*Run, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[id]
	return r, ok
}

// List returns every kept run, newest first.
func (m *Manager) List() []*Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trimLocked()
	out := make([]*Run, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		out = append(out, m.runs[m.order[i]])
	}
	return out
}

// Active returns the progress of the runs still running, oldest first.
func (m *Manager) Active() []Progress {
	m.mu.Lock()
	runs := make([]*Run, 0, len(m.order))
	for _, id := range m.order {
		r := m.runs[id]
		select {
		case <-r.done:
		default:
			runs = append(runs, r)
		}
	}
	m.mu.Unlock()
	out := make([]Progress, 0, len(runs))
	for _, r := range runs {
		if p := r.Progress(); p.Status == StatusRunning {
			out = append(out, p)
		}
	}
	return out
}

// Close stops every run, refuses new ones and waits for the runs to end
// until ctx ends.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	for _, r := range m.runs {
		r.Stop()
	}
	m.mu.Unlock()
	m.cancel()
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// client builds the HTTP client of one run. Runs against this proxy dial its
// data-plane address whatever the URL names; no run follows redirects or
// uses an environment proxy, so a response cannot send a run elsewhere.
func (m *Manager) client(c *compiled) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	conns := max(c.maxInFlight, maxConcurrency(c))
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		MaxIdleConns:           conns,
		MaxIdleConnsPerHost:    conns,
		IdleConnTimeout:        30 * time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 1 << 20,
		ForceAttemptHTTP2:      false,
	}
	if c.self {
		self := m.self
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, self)
		}
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func maxConcurrency(c *compiled) int {
	n := 0
	for _, p := range c.phases {
		n = max(n, p.conc0, p.conc1)
	}
	return n
}

// redactHeaders copies headers for the report, masking credential values.
func redactHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	secret := capture.DefaultRedactHeaders()
	out := make(map[string]string, len(h))
	for k, v := range h {
		if slices.ContainsFunc(secret, func(s string) bool { return strings.EqualFold(s, k) }) {
			v = "[REDACTED]"
		}
		out[k] = v
	}
	return out
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
