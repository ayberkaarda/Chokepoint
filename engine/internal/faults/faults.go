// Package faults injects failures into requests: a delay before forwarding,
// an error status answered without contacting the upstream, or a dropped
// client connection. A route's faults are compiled once per rule set into a
// Set; each request draws one random number per fault it evaluates.
//
// Faults run inside the circuit breaker and the capture tap, so what they
// inject looks to both like the upstream's own behaviour: an injected 5xx or
// drop counts as a breaker failure, and injected answers are captured.
package faults

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
)

// Header marks responses a fault acted on; its values name the fault types
// applied ("delay", "status"), one value per fault.
const Header = proxy.FaultHeader

// Kind is a fault type.
type Kind uint8

// Fault types.
const (
	Delay Kind = iota
	Status
	Drop
)

// String returns the type's name as written in the rules.
func (k Kind) String() string {
	switch k {
	case Delay:
		return config.FaultDelay
	case Status:
		return config.FaultStatus
	case Drop:
		return config.FaultDrop
	}
	return "unknown"
}

// Rand returns a uniformly distributed number in [0, 1). It is called
// concurrently by every request on a route with faults.
type Rand func() float64

// DefaultRand draws from the runtime's per-thread generator: no lock is
// shared between requests.
func DefaultRand() float64 { return rand.Float64() }

type fault struct {
	kind   Kind
	p      float64
	delay  time.Duration
	jitter time.Duration
	code   int
	body   []byte
}

// Set is the compiled, immutable fault list of one route.
type Set struct {
	faults []fault
}

// Compile builds a Set from validated rules; it returns nil when fs is empty.
func Compile(fs []config.Fault) *Set {
	if len(fs) == 0 {
		return nil
	}
	s := &Set{faults: make([]fault, 0, len(fs))}
	for _, f := range fs {
		c := fault{p: f.Probability}
		switch f.Type {
		case config.FaultDelay:
			c.kind = Delay
			c.delay = time.Duration(f.Ms) * time.Millisecond
			c.jitter = time.Duration(f.JitterMs) * time.Millisecond
		case config.FaultStatus:
			c.kind = Status
			c.code = f.Code
			c.body = []byte(f.Body)
			if f.Body == "" {
				c.body = []byte("injected fault: " + strconv.Itoa(f.Code) + " " + http.StatusText(f.Code) + "\n")
			}
		case config.FaultDrop:
			c.kind = Drop
		default:
			continue // refused by validation
		}
		s.faults = append(s.faults, c)
	}
	return s
}

// Plan is what a Set decided for one request.
type Plan struct {
	// Delay is the total of the delay faults that fired.
	Delay time.Duration
	// Delays is how many delay faults fired.
	Delays int
	// End is the status or drop fault that fired, nil when none did.
	end *fault
}

// Ends reports whether the plan answers or drops the request instead of
// forwarding it, and how.
func (p Plan) Ends() (Kind, bool) {
	if p.end == nil {
		return 0, false
	}
	return p.end.kind, true
}

// Roll decides which faults apply to one request. Faults are evaluated in
// order, each with its own draw: every delay that fires adds to the delay,
// and the first status or drop that fires ends the evaluation (the faults
// after it are not drawn). A probability of 0 never fires and 1 always does.
func (s *Set) Roll(rnd Rand) Plan {
	var p Plan
	if s == nil {
		return p
	}
	for i := range s.faults {
		f := &s.faults[i]
		if f.p <= 0 || rnd() >= f.p {
			continue
		}
		if f.kind == Delay {
			d := f.delay
			if f.jitter > 0 {
				d += time.Duration((2*rnd() - 1) * float64(f.jitter))
			}
			p.Delay += max(d, 0)
			p.Delays++
			continue
		}
		p.end = f
		break
	}
	return p
}

// Counter receives one call per fault applied to a request.
type Counter func(ctx context.Context, k Kind)

// Serve applies the Set to one request: it rolls a plan, counts the faults
// that fired, waits out the delay (giving up as soon as the client leaves),
// then answers or drops the request, or passes it to next.
func (s *Set) Serve(w http.ResponseWriter, r *http.Request, next http.Handler, rnd Rand, count Counter) {
	p := s.Roll(rnd)
	ctx := r.Context()
	for range p.Delays {
		count(ctx, Delay)
		w.Header().Add(Header, Delay.String())
	}
	if p.Delay > 0 && !sleep(ctx, p.Delay) {
		return // the client is gone; observe records 499
	}
	if p.end == nil {
		next.ServeHTTP(w, r)
		return
	}
	count(ctx, p.end.kind)
	if p.end.kind == Drop {
		drop(w, r)
		return
	}
	respond(w, r, p.end.code, p.end.body)
}

// sleep waits for d or until ctx ends, whichever comes first; it reports
// whether the full delay passed. No goroutine outlives it.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func respond(w http.ResponseWriter, r *http.Request, code int, body []byte) {
	h := w.Header()
	h.Add(Header, Status.String())
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	if code == http.StatusNoContent || code == http.StatusNotModified {
		w.WriteHeader(code)
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// drop closes the client connection without writing anything. Where the
// connection cannot be hijacked (HTTP/2) the handler is aborted instead,
// which resets the stream; net/http does not log that panic.
func drop(w http.ResponseWriter, r *http.Request) {
	proxy.MarkDropped(r.Context())
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	_ = conn.Close()
}
