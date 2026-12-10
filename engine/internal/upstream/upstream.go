// Package upstream implements the demo services the proxy is exercised
// against: healthy, slow, flaky, degrading and tail.
package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"mime"
	"net/http"
	"sync/atomic"
	"time"
)

// Modes.
const (
	ModeHealthy   = "healthy"
	ModeSlow      = "slow"
	ModeFlaky     = "flaky"
	ModeDegrading = "degrading"
	// ModeTail answers in Latency, except a TailRate fraction of requests
	// that take TailLatency: a heavy tail for hedging experiments.
	ModeTail = "tail"
)

// Options tune the behaviour of each mode.
type Options struct {
	Mode string
	// Slow: latency is lognormal with this median and sigma (of the underlying normal).
	SlowMedian time.Duration
	SlowSigma  float64
	// MaxLatency caps any sampled latency.
	MaxLatency time.Duration
	// Healthy and tail: fixed service time added to every answer (default 0).
	Latency time.Duration
	// Flaky: fraction of requests answered with ErrorCode, in [0, 1].
	ErrorRate float64
	// ErrorCode is the status of a flaky failure (default 500).
	ErrorCode int
	// Tail: fraction of requests, in [0, 1], that take TailLatency instead
	// of Latency.
	TailRate    float64
	TailLatency time.Duration
	// Degrading: latency = BaseLatency * (1 + (inflight/Knee)^2).
	BaseLatency time.Duration
	Knee        float64
}

// DefaultOptions returns sensible demo defaults for a mode.
func DefaultOptions(mode string) Options {
	return Options{
		Mode:        mode,
		SlowMedian:  200 * time.Millisecond,
		SlowSigma:   0.6,
		MaxLatency:  10 * time.Second,
		ErrorRate:   0.2,
		ErrorCode:   http.StatusInternalServerError,
		TailRate:    0.05,
		TailLatency: 300 * time.Millisecond,
		BaseLatency: 10 * time.Millisecond,
		Knee:        32,
	}
}

// Validate checks the options.
func (o Options) Validate() error {
	switch o.Mode {
	case ModeHealthy, ModeSlow, ModeFlaky, ModeDegrading, ModeTail:
	default:
		return fmt.Errorf("unknown mode %q (want healthy, slow, flaky, degrading or tail)", o.Mode)
	}
	if !(o.ErrorRate >= 0 && o.ErrorRate <= 1) {
		return fmt.Errorf("error rate %v outside [0, 1]", o.ErrorRate)
	}
	if !(o.TailRate >= 0 && o.TailRate <= 1) {
		return fmt.Errorf("tail rate %v outside [0, 1]", o.TailRate)
	}
	if o.ErrorCode != 0 && (o.ErrorCode < 400 || o.ErrorCode > 599) {
		return fmt.Errorf("error code %d outside [400, 599]", o.ErrorCode)
	}
	if o.SlowSigma < 0 || o.SlowMedian < 0 || o.BaseLatency < 0 || o.Latency < 0 || o.TailLatency < 0 || o.MaxLatency <= 0 {
		return fmt.Errorf("latency settings must not be negative")
	}
	if o.Knee <= 0 {
		return fmt.Errorf("knee must be positive")
	}
	return nil
}

// Service is a demo upstream.
type Service struct {
	opts     Options
	inflight atomic.Int64
	served   atomic.Int64 // requests answered outside /healthz
	// Random sources and sleep are swappable in tests.
	uniform func() float64
	normal  func() float64
	sleep   func(context.Context, time.Duration) error
}

// New validates opts and returns a service.
func New(opts Options) (*Service, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	return &Service{opts: opts, uniform: rand.Float64, normal: rand.NormFloat64, sleep: sleepCtx}, nil
}

// Handler serves /healthz and answers every other path according to the mode.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "mode": s.opts.Mode, "served": s.served.Load()})
	})
	mux.HandleFunc("/", s.serve)
	return mux
}

type reply struct {
	Mode      string  `json:"mode"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	LatencyMs float64 `json:"latency_ms"`
	Inflight  int64   `json:"inflight,omitempty"`
	Error     string  `json:"error,omitempty"`
	// Echo is the request body when it is a JSON document of at most
	// maxEcho bytes, so that a replay with an edited body shows a diff.
	Echo json.RawMessage `json:"echo,omitempty"`
}

// maxEcho caps the request body echoed back.
const maxEcho = 64 << 10

// echo returns the request body if it is a small JSON document.
func echo(r *http.Request) json.RawMessage {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, maxEcho+1))
	if err != nil || len(b) > maxEcho || !json.Valid(b) {
		return nil
	}
	return b
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	n := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	s.served.Add(1)

	rep := reply{Mode: s.opts.Mode, Method: r.Method, Path: r.URL.Path, Echo: echo(r)}
	delay := s.latency(n)
	if delay > 0 {
		if err := s.sleep(r.Context(), delay); err != nil {
			return // client went away
		}
	}
	rep.LatencyMs = float64(delay) / float64(time.Millisecond)

	code := http.StatusOK
	switch s.opts.Mode {
	case ModeFlaky:
		if s.uniform() < s.opts.ErrorRate {
			code = s.opts.ErrorCode
			if code == 0 {
				code = http.StatusInternalServerError
			}
			rep.Error = "injected failure"
		}
	case ModeDegrading:
		rep.Inflight = n
	}
	writeJSON(w, code, rep)
}

// latency returns the delay for a request given the in-flight count including itself.
func (s *Service) latency(inflight int64) time.Duration {
	var d float64
	switch s.opts.Mode {
	case ModeHealthy:
		d = float64(s.opts.Latency)
	case ModeTail:
		d = float64(s.opts.Latency)
		if s.uniform() < s.opts.TailRate {
			d = float64(s.opts.TailLatency)
		}
	case ModeSlow:
		d = float64(s.opts.SlowMedian) * math.Exp(s.opts.SlowSigma*s.normal())
	case ModeDegrading:
		x := float64(inflight) / s.opts.Knee
		d = float64(s.opts.BaseLatency) * (1 + x*x)
	}
	// Compare in float64 so huge samples cannot overflow the Duration conversion.
	return time.Duration(math.Min(d, float64(s.opts.MaxLatency)))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
