package config

import (
	"errors"
	"fmt"

	"slices"
	"strconv"
	"strings"
	"time"
)

// Retry conditions besides status codes.
const (
	// RetryConnectError matches a request that never reached the upstream:
	// the connection could not be established.
	RetryConnectError = "connect_error"
)

// Retry and hedging limits.
const (
	MaxRetryAttempts     = 5                       // attempts per request, the first included
	MaxRetryMinPerSecond = 1000                    // retry reserve per second
	MaxRetryBackoff      = 5 * time.Second         // base back-off
	MaxHedgeExtra        = 2                       // extra copies per request
	MaxHedgeDelay        = 60 * time.Second        // longest hedge delay (after, max_delay)
	DefaultRetryBackoff  = 25 * time.Millisecond   // base back-off when unset
	DefaultHedgeBudget   = 0.05                    // hedge budget_ratio when unset
	DefaultHedgeMinDelay = 5 * time.Millisecond    // floor of a percentile delay
	DefaultHedgeMaxDelay = 1000 * time.Millisecond // ceiling and fallback of a percentile delay
)

// DefaultRetryOn is the retry condition list used when Retry.On is empty.
var DefaultRetryOn = []string{RetryConnectError, "502", "503", "504"}

// Retry re-sends a request whose attempt failed, within a budget.
//
// Attempts is the most attempts per client request, the first included
// (2 to MaxRetryAttempts). On lists the conditions that make an attempt
// retryable: connect_error, or a 5xx status code; a status matches the
// upstream's answer as well as the answer the proxy gives for a failed
// exchange (502 for a broken connection, 504 for a timeout). Empty uses
// DefaultRetryOn.
//
// Retries are capped by a budget: over a rolling 10s window, retries may not
// exceed BudgetRatio times the route's successful requests plus
// MinPerSecond per second of the window. Backoff is the base of an
// exponential back-off between attempts, half of each pause jittered (default
// DefaultRetryBackoff).
type Retry struct {
	Attempts     int           `yaml:"attempts" json:"attempts"`
	BudgetRatio  float64       `yaml:"budget_ratio" json:"budget_ratio"`
	MinPerSecond int           `yaml:"min_per_second,omitempty" json:"min_per_second,omitempty"`
	On           []string      `yaml:"on,omitempty" json:"on,omitempty"`
	Backoff      time.Duration `yaml:"backoff,omitempty" json:"backoff,omitempty"`
}

// Hedge sends an extra copy of a safe request (GET, HEAD, OPTIONS) without a
// body when the upstream has not answered within a delay; the first response
// headers win and the other attempts are cancelled. Only the first attempt
// round is hedged, never a retry.
//
// After is the delay: a fixed duration such as "50ms", or a percentile (p50
// to p99.9) of the route's upstream time to response headers over the last
// 10s, clamped to [MinDelay, MaxDelay]; MaxDelay is also used while the
// route has too few samples. MaxExtra caps the extra
// copies per request (1 to MaxHedgeExtra, default 1), each sent one delay
// after the previous one. BudgetRatio caps hedges at that fraction of the
// route's requests over a rolling 10s window (default DefaultHedgeBudget).
type Hedge struct {
	After       string        `yaml:"after" json:"after"`
	MaxExtra    int           `yaml:"max_extra,omitempty" json:"max_extra,omitempty"`
	BudgetRatio float64       `yaml:"budget_ratio,omitempty" json:"budget_ratio,omitempty"`
	MinDelay    time.Duration `yaml:"min_delay,omitempty" json:"min_delay,omitempty"`
	MaxDelay    time.Duration `yaml:"max_delay,omitempty" json:"max_delay,omitempty"`
}

// Equal reports whether r and o configure the same retries.
func (r *Retry) Equal(o *Retry) bool {
	if r == nil || o == nil {
		return r == o
	}
	return r.Attempts == o.Attempts && r.BudgetRatio == o.BudgetRatio && r.MinPerSecond == o.MinPerSecond &&
		r.Backoff == o.Backoff && slices.Equal(r.On, o.On)
}

// Equal reports whether h and o configure the same hedging.
func (h *Hedge) Equal(o *Hedge) bool {
	if h == nil || o == nil {
		return h == o
	}
	return *h == *o
}

// Conditions returns On, or DefaultRetryOn when On is empty.
func (r *Retry) Conditions() []string {
	if len(r.On) == 0 {
		return DefaultRetryOn
	}
	return r.On
}

// ParseHedgeAfter parses a hedge delay: "pNN" returns the quantile in
// (0, 1) and a zero duration, a duration string returns it and a zero
// quantile.
func ParseHedgeAfter(s string) (q float64, d time.Duration, err error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(strings.ToLower(s), "p"); ok {
		v, err := strconv.ParseFloat(rest, 64)
		// Written so that NaN fails too.
		if err != nil || !(v >= 50 && v <= 99.9) {
			return 0, 0, fmt.Errorf("want a percentile p50 to p99.9 or a duration, got %q", s)
		}
		return v / 100, 0, nil
	}
	d, err = time.ParseDuration(s)
	if err != nil {
		return 0, 0, fmt.Errorf("want a percentile p50 to p99.9 or a duration, got %q", s)
	}
	if d <= 0 || d > MaxHedgeDelay {
		return 0, 0, fmt.Errorf("duration must be in (0, %s], got %s", MaxHedgeDelay, d)
	}
	return 0, d, nil
}

func (r *Retry) validate() []error {
	var errs []error
	if r.Attempts < 2 || r.Attempts > MaxRetryAttempts {
		errs = append(errs, fmt.Errorf("retry.attempts must be in [2, %d] (the first attempt included)", MaxRetryAttempts))
	}
	// Written so that NaN fails too.
	if !(r.BudgetRatio > 0 && r.BudgetRatio <= 1) {
		errs = append(errs, errors.New("retry.budget_ratio must be in (0, 1]"))
	}
	if r.MinPerSecond < 0 || r.MinPerSecond > MaxRetryMinPerSecond {
		errs = append(errs, fmt.Errorf("retry.min_per_second must be in [0, %d]", MaxRetryMinPerSecond))
	}
	if r.Backoff < 0 || r.Backoff > MaxRetryBackoff {
		errs = append(errs, fmt.Errorf("retry.backoff must be in [0, %s]", MaxRetryBackoff))
	}
	if len(r.On) > 16 {
		errs = append(errs, errors.New("retry.on: at most 16 conditions"))
	}
	for _, c := range r.On {
		if c == RetryConnectError {
			continue
		}
		if n, err := strconv.Atoi(c); err != nil || n < 500 || n > 599 {
			errs = append(errs, fmt.Errorf("retry.on: want %s or a 5xx status code, got %q", RetryConnectError, c))
		}
	}
	return errs
}

func (h *Hedge) validate() []error {
	var errs []error
	if _, _, err := ParseHedgeAfter(h.After); err != nil {
		errs = append(errs, fmt.Errorf("hedge.after: %w", err))
	}
	if h.MaxExtra < 0 || h.MaxExtra > MaxHedgeExtra {
		errs = append(errs, fmt.Errorf("hedge.max_extra must be in [1, %d] (0 means 1)", MaxHedgeExtra))
	}
	if !(h.BudgetRatio >= 0 && h.BudgetRatio <= 1) {
		errs = append(errs, errors.New("hedge.budget_ratio must be in (0, 1] (0 means the default)"))
	}
	if h.MinDelay < 0 || h.MinDelay > MaxHedgeDelay || h.MaxDelay < 0 || h.MaxDelay > MaxHedgeDelay {
		errs = append(errs, fmt.Errorf("hedge.min_delay and hedge.max_delay must be in [0, %s]", MaxHedgeDelay))
	}
	if h.MaxDelay > 0 && h.MinDelay > h.MaxDelay {
		errs = append(errs, errors.New("hedge.min_delay must not exceed hedge.max_delay"))
	}
	return errs
}

// HedgeSettings are a Hedge with its defaults filled in.
type HedgeSettings struct {
	Quantile    float64       // > 0: the delay follows this latency percentile
	Fixed       time.Duration // > 0: a fixed delay
	MaxExtra    int
	BudgetRatio float64
	MinDelay    time.Duration
	MaxDelay    time.Duration
}

// Settings returns h with its defaults filled in. h must be valid.
func (h *Hedge) Settings() HedgeSettings {
	q, d, _ := ParseHedgeAfter(h.After)
	s := HedgeSettings{
		Quantile: q, Fixed: d, MaxExtra: h.MaxExtra, BudgetRatio: h.BudgetRatio,
		MinDelay: h.MinDelay, MaxDelay: h.MaxDelay,
	}
	if s.MaxExtra == 0 {
		s.MaxExtra = 1
	}
	if s.BudgetRatio == 0 {
		s.BudgetRatio = DefaultHedgeBudget
	}
	if s.MinDelay == 0 {
		s.MinDelay = DefaultHedgeMinDelay
	}
	if s.MaxDelay == 0 {
		s.MaxDelay = max(DefaultHedgeMaxDelay, s.MinDelay)
	}
	return s
}
