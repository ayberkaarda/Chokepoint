package loadgen

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Models.
const (
	ModelOpen   = "open"
	ModelClosed = "closed"
)

// Scenario bounds that do not depend on Limits.
const (
	MaxStages      = 20
	MaxSteps       = 100
	MaxPhases      = 200
	MaxHeaders     = 32
	MaxHeaderBytes = 8 << 10
	MaxNameLen     = 100
	MaxPathLen     = 2048
	// DefaultTimeout bounds one request when the scenario sets none.
	DefaultTimeout = 10 * time.Second
	// DefaultSLOPercentile and DefaultSLOSustain apply when an SLO leaves
	// them out.
	DefaultSLOPercentile = 99
	DefaultSLOSustain    = 2
)

// Duration is a time.Duration written in JSON as a Go duration string such
// as "250ms" or "30s".
type Duration time.Duration

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`want a duration string such as "30s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration %q: %w", s, err)
	}
	*d = Duration(v)
	return nil
}

// Scenario describes one load run: what to request and the stages that
// shape the load over time.
type Scenario struct {
	// Name is a free label for the run.
	Name string `json:"name,omitempty"`
	// Target is empty for this proxy's own data-plane listener, or one of the
	// base URLs the operator allowed (CHOKEPOINT_LOADGEN_TARGETS).
	Target string `json:"target,omitempty"`
	// Method defaults to GET.
	Method string `json:"method,omitempty"`
	// Path is an origin-form path, optionally with a query: "/reports?x=1".
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	// Body is sent as is with every request.
	Body string `json:"body,omitempty"`
	// Timeout bounds one request from the moment it is sent (DefaultTimeout
	// when zero).
	Timeout Duration `json:"timeout,omitempty"`
	// MaxInFlight caps the requests an open-model stage has outstanding;
	// intended sends beyond it wait in a bounded queue, measured from their
	// intended time, and are counted as missed when the queue is full.
	// Defaults to the concurrency limit.
	MaxInFlight int     `json:"max_in_flight,omitempty"`
	Stages      []Stage `json:"stages"`
	SLO         *SLO    `json:"slo,omitempty"`
}

// Stage is one part of a scenario. An open stage sends at Rate requests per
// second (linearly to ToRate when set, or in Steps equal steps from Rate to
// ToRate when Steps > 1). A closed stage runs Concurrency workers that each
// send, wait for the answer, pause ThinkTime and send again (linearly or in
// steps to ToConcurrency when set).
type Stage struct {
	Model         string   `json:"model"`
	Duration      Duration `json:"duration"`
	Rate          float64  `json:"rate,omitempty"`
	ToRate        *float64 `json:"to_rate,omitempty"`
	Concurrency   int      `json:"concurrency,omitempty"`
	ToConcurrency *int     `json:"to_concurrency,omitempty"`
	Steps         int      `json:"steps,omitempty"`
	ThinkTime     Duration `json:"think_time,omitempty"`
}

// SLO is a latency objective: the Percentile of latency (from the intended
// send time) must stay at or below LatencyMs. A crossing is the first second
// above it that stays above for SustainS seconds with data (or until the
// run ends).
type SLO struct {
	Percentile float64 `json:"percentile,omitempty"`
	LatencyMs  float64 `json:"latency_ms"`
	SustainS   int     `json:"sustain_s,omitempty"`
}

// Limits bound what a scenario may ask for and what the manager keeps.
type Limits struct {
	MaxRPS         float64
	MaxConcurrency int
	MaxDuration    time.Duration
	MaxTimeout     time.Duration
	MaxBody        int
	// QueueSize bounds the intended sends of an open-model run waiting for a
	// free in-flight slot.
	QueueSize int
	// MaxRuns is how many runs may be active at once.
	MaxRuns int
	// History is how many finished reports are kept.
	History int
}

// Default limits.
const (
	DefaultMaxRPS         = 5000
	DefaultMaxConcurrency = 1000
	DefaultMaxDuration    = 10 * time.Minute
	// MaxDurationCeiling bounds Limits.MaxDuration: a report keeps one
	// point per second in memory and renders them.
	MaxDurationCeiling = time.Hour
	DefaultMaxTimeout  = time.Minute
	DefaultMaxBody     = 64 << 10
	DefaultQueueSize   = 10000
	DefaultMaxRuns     = 1
	DefaultHistory     = 20
)

func (l Limits) withDefaults() Limits {
	if l.MaxRPS <= 0 {
		l.MaxRPS = DefaultMaxRPS
	}
	if l.MaxConcurrency <= 0 {
		l.MaxConcurrency = DefaultMaxConcurrency
	}
	if l.MaxDuration <= 0 {
		l.MaxDuration = DefaultMaxDuration
	}
	if l.MaxTimeout <= 0 {
		l.MaxTimeout = DefaultMaxTimeout
	}
	if l.MaxBody <= 0 {
		l.MaxBody = DefaultMaxBody
	}
	if l.QueueSize <= 0 {
		l.QueueSize = DefaultQueueSize
	}
	if l.MaxRuns <= 0 {
		l.MaxRuns = DefaultMaxRuns
	}
	if l.History <= 0 {
		l.History = DefaultHistory
	}
	return l
}

// ValidationError lists every problem of a scenario.
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string {
	return "invalid scenario: " + strings.Join(e.Problems, "; ")
}

// phase is one constant or linearly changing segment of the load: a stage,
// or one step of a stepped stage.
type phase struct {
	stage, step  int
	model        string
	start, dur   time.Duration // start is the offset from the run start
	rate0, rate1 float64
	conc0, conc1 int
	think        time.Duration
}

// arrival returns the offset within the phase of the k-th (from 0) intended
// send of an open phase, or false when there is none. The rate changes
// linearly from rate0 to rate1, so the expected number of sends by time t is
// N(t) = rate0*t + a*t²/2; the k-th send is placed where N(t) = k + 1/2,
// which spaces a constant rate evenly with half an interval at each edge.
func (p *phase) arrival(k int) (time.Duration, bool) {
	d := p.dur.Seconds()
	a := (p.rate1 - p.rate0) / d
	n := float64(k) + 0.5
	disc := p.rate0*p.rate0 + 2*a*n
	if disc < 0 {
		return 0, false
	}
	// 2n / (r0 + sqrt(disc)) is (-r0 + sqrt(disc)) / a without cancellation,
	// and n / r0 when a is zero.
	den := p.rate0 + math.Sqrt(disc)
	if den <= 0 {
		return 0, false
	}
	t := 2 * n / den
	if t >= d {
		return 0, false
	}
	return time.Duration(t * float64(time.Second)), true
}

// concurrencyAt returns the closed phase's worker count at offset t.
func (p *phase) concurrencyAt(t time.Duration) int {
	if p.conc0 == p.conc1 || p.dur <= 0 {
		return p.conc0
	}
	f := min(max(float64(t)/float64(p.dur), 0), 1)
	return int(math.Round(float64(p.conc0) + f*float64(p.conc1-p.conc0)))
}

// forbiddenHeaders cannot be set by a scenario: the client sets or computes
// them, they would let a run spoof the client address to the upstream, or
// (the idempotency keys) they would let the client retry a request, and a
// load run sends every request exactly once.
var forbiddenHeaders = []string{
	"Host", "Content-Length", "Transfer-Encoding", "Connection", "Proxy-Connection", "Keep-Alive",
	"Upgrade", "Te", "Trailer", "Expect", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host",
	"X-Forwarded-Proto", "X-Forwarded-Port", "X-Forwarded-Prefix", "X-Forwarded-Server",
	"X-Original-Forwarded-For", "X-Real-Ip", "X-Client-Ip", "Client-Ip", "True-Client-Ip",
	"Cf-Connecting-Ip", "Fastly-Client-Ip", "X-Cluster-Client-Ip", "X-Envoy-External-Address",
	"Idempotency-Key", "X-Idempotency-Key",
}

var allowedMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// compiled is a validated scenario ready to run.
type compiled struct {
	sc          Scenario
	base        string // scheme://host[/prefix] the path is appended to
	self        bool
	method      string
	header      http.Header
	timeout     time.Duration
	maxInFlight int
	phases      []phase
	total       time.Duration
	slo         *SLO
	body        []byte
	queueSize   int
	maxRPS      float64 // Limits.MaxRPS: closed stages are paced to it
}

// compile validates sc against the limits and the allowed targets and
// expands its stages into phases.
func compile(sc Scenario, lim Limits, self string, targets []string) (*compiled, error) {
	var probs []string
	bad := func(format string, args ...any) { probs = append(probs, fmt.Sprintf(format, args...)) }
	c := &compiled{sc: sc}

	if len(sc.Name) > MaxNameLen {
		bad("name is longer than %d bytes", MaxNameLen)
	}
	switch sc.Target {
	case "":
		c.base, c.self = self, true
	default:
		norm, err := normalizeTarget(sc.Target)
		switch {
		case err != nil:
			bad("target: %v", err)
		case !containsString(targets, norm):
			bad("target %q is not allowed: only this proxy is a target unless CHOKEPOINT_LOADGEN_TARGETS lists the base URL", sc.Target)
		default:
			c.base = norm
		}
	}

	c.method = strings.ToUpper(sc.Method)
	if c.method == "" {
		c.method = http.MethodGet
	}
	if !containsString(allowedMethods, c.method) {
		bad("method %q is not one of %s", sc.Method, strings.Join(allowedMethods, ", "))
	}
	if err := checkPath(sc.Path); err != nil {
		bad("path: %v", err)
	}
	c.header = http.Header{}
	if len(sc.Headers) > MaxHeaders {
		bad("at most %d headers", MaxHeaders)
	}
	size := 0
	for name, v := range sc.Headers {
		size += len(name) + len(v)
		canon := http.CanonicalHeaderKey(name)
		switch {
		case !validToken(name):
			bad("header name %q is not a valid token", name)
		case containsFold(forbiddenHeaders, canon):
			bad("header %s cannot be set", canon)
		case !validHeaderValue(v):
			bad("header %s has a control character in its value", canon)
		case len(c.header[canon]) > 0:
			bad("header %s is set twice", canon)
		default:
			c.header.Set(canon, v)
		}
	}
	if size > MaxHeaderBytes {
		bad("headers are larger than %d bytes", MaxHeaderBytes)
	}
	if len(sc.Body) > lim.MaxBody {
		bad("body is larger than %d bytes", lim.MaxBody)
	}

	c.timeout = time.Duration(sc.Timeout)
	switch {
	case c.timeout == 0:
		c.timeout = min(DefaultTimeout, lim.MaxTimeout)
	case c.timeout < time.Millisecond || c.timeout > lim.MaxTimeout:
		bad("timeout must be from 1ms to %s", lim.MaxTimeout)
	}
	c.maxInFlight = sc.MaxInFlight
	switch {
	case c.maxInFlight == 0:
		c.maxInFlight = lim.MaxConcurrency
	case c.maxInFlight < 1 || c.maxInFlight > lim.MaxConcurrency:
		bad("max_in_flight must be from 1 to %d", lim.MaxConcurrency)
	}

	if len(sc.Stages) == 0 {
		bad("at least one stage is required")
	}
	if len(sc.Stages) > MaxStages {
		bad("at most %d stages", MaxStages)
	}
	over := false
	for i, st := range sc.Stages {
		probs = append(probs, stageProblems(i, st, lim)...)
		// Each stage is at most MaxDuration (stageProblems), and the sum is
		// checked before it grows, so it can never overflow.
		d := time.Duration(st.Duration)
		if d <= 0 || d > lim.MaxDuration {
			continue
		}
		if c.total > lim.MaxDuration-d {
			over = true
			continue
		}
		for _, p := range compileStage(i, st, lim, &c.total) {
			if len(c.phases) < MaxPhases {
				c.phases = append(c.phases, p)
			}
		}
	}
	if over {
		bad("the stages last longer than the limit of %s", lim.MaxDuration)
	}
	if n := countPhases(sc.Stages); n > MaxPhases {
		bad("the stages expand to %d phases, more than %d", n, MaxPhases)
	}

	if sc.SLO != nil {
		s := *sc.SLO
		if s.Percentile == 0 {
			s.Percentile = DefaultSLOPercentile
		}
		if s.SustainS == 0 {
			s.SustainS = DefaultSLOSustain
		}
		if s.Percentile < 50 || s.Percentile > 99.99 || math.IsNaN(s.Percentile) {
			bad("slo.percentile must be from 50 to 99.99")
		}
		if !(s.LatencyMs > 0) || math.IsInf(s.LatencyMs, 0) {
			bad("slo.latency_ms must be positive")
		}
		if s.SustainS < 1 || s.SustainS > 60 {
			bad("slo.sustain_s must be from 1 to 60")
		}
		c.slo = &s
	}
	if len(probs) > 0 {
		return nil, &ValidationError{Problems: probs}
	}
	return c, nil
}

func countPhases(stages []Stage) int {
	n := 0
	for _, st := range stages {
		n += max(st.Steps, 1)
	}
	return n
}

// stageProblems validates one stage.
func stageProblems(i int, st Stage, lim Limits) []string {
	var probs []string
	bad := func(format string, args ...any) {
		probs = append(probs, fmt.Sprintf("stages[%d]: ", i)+fmt.Sprintf(format, args...))
	}
	d := time.Duration(st.Duration)
	if d < time.Second || d > lim.MaxDuration {
		bad("duration must be from 1s to %s", lim.MaxDuration)
	}
	if st.Steps < 0 || st.Steps > MaxSteps {
		bad("steps must be from 0 to %d", MaxSteps)
	}
	if st.Steps > 1 && d/time.Duration(st.Steps) < time.Second {
		bad("each step must last at least 1s")
	}
	if st.ThinkTime < 0 || time.Duration(st.ThinkTime) > lim.MaxTimeout {
		bad("think_time must be from 0 to %s", lim.MaxTimeout)
	}
	switch st.Model {
	case ModelOpen:
		if st.Concurrency != 0 || st.ToConcurrency != nil || st.ThinkTime != 0 {
			bad("concurrency, to_concurrency and think_time belong to closed stages")
		}
		to := st.Rate
		if st.ToRate != nil {
			to = *st.ToRate
		}
		for _, r := range []float64{st.Rate, to} {
			if !(r >= 0) || r > lim.MaxRPS {
				bad("rates must be from 0 to %g requests per second", lim.MaxRPS)
				break
			}
		}
		if st.Rate == 0 && to == 0 {
			bad("rate or to_rate must be positive")
		}
		if st.Steps > 1 && st.ToRate == nil {
			bad("steps need to_rate")
		}
	case ModelClosed:
		if st.Rate != 0 || st.ToRate != nil {
			bad("rate and to_rate belong to open stages")
		}
		to := st.Concurrency
		if st.ToConcurrency != nil {
			to = *st.ToConcurrency
		}
		if st.Concurrency < 0 || to < 0 || st.Concurrency > lim.MaxConcurrency || to > lim.MaxConcurrency {
			bad("concurrency must be from 0 to %d", lim.MaxConcurrency)
		}
		if st.Concurrency == 0 && to == 0 {
			bad("concurrency or to_concurrency must be positive")
		}
		if st.Steps > 1 && st.ToConcurrency == nil {
			bad("steps need to_concurrency")
		}
	default:
		bad("model must be %q or %q", ModelOpen, ModelClosed)
	}
	return probs
}

// compileStage expands a stage into its phases and advances *at by its
// duration. Invalid stages are reported by stageProblems.
func compileStage(i int, st Stage, lim Limits, at *time.Duration) []phase {
	d := time.Duration(st.Duration)
	if d <= 0 || st.Steps < 0 || st.Steps > MaxSteps {
		return nil
	}
	steps := max(st.Steps, 1)
	r0, r1 := st.Rate, st.Rate
	if st.ToRate != nil {
		r1 = *st.ToRate
	}
	c0, c1 := st.Concurrency, st.Concurrency
	if st.ToConcurrency != nil {
		c1 = *st.ToConcurrency
	}
	out := make([]phase, 0, steps)
	stepDur := d / time.Duration(steps)
	for s := range steps {
		p := phase{stage: i, step: s, model: st.Model, start: *at, dur: stepDur, think: min(time.Duration(st.ThinkTime), lim.MaxTimeout)}
		if s == steps-1 {
			p.dur = d - stepDur*time.Duration(steps-1)
		}
		if steps == 1 {
			p.rate0, p.rate1, p.conc0, p.conc1 = r0, r1, c0, c1
		} else {
			f := float64(s) / float64(steps-1)
			p.rate0 = r0 + f*(r1-r0)
			p.rate1 = p.rate0
			p.conc0 = int(math.Round(float64(c0) + f*float64(c1-c0)))
			p.conc1 = p.conc0
		}
		*at += p.dur
		out = append(out, p)
	}
	return out
}

// normalizeTarget reduces a base URL to scheme://host[/path] without a
// trailing slash, refusing anything that is not a plain http(s) base.
func normalizeTarget(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("not a URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("want an http or https URL")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("want scheme://host[:port][/path] without credentials, query or fragment")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + strings.TrimSuffix(u.EscapedPath(), "/"), nil
}

// NormalizeTargets validates an allowlist of base URLs.
func NormalizeTargets(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		n, err := normalizeTarget(r)
		if err != nil {
			return nil, fmt.Errorf("loadgen target %q: %w", r, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// checkPath accepts an origin-form path with an optional query.
func checkPath(p string) error {
	switch {
	case p == "":
		return errors.New("required")
	case len(p) > MaxPathLen:
		return fmt.Errorf("longer than %d bytes", MaxPathLen)
	case !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//"):
		return errors.New("must start with a single /")
	case strings.Contains(p, "#"):
		return errors.New("must not contain a fragment")
	}
	for i := 0; i < len(p); i++ {
		if p[i] <= ' ' || p[i] == 0x7f {
			return errors.New("must not contain spaces or control characters")
		}
	}
	u, err := url.ParseRequestURI(p)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return errors.New("must be an origin-form path such as /orders?x=1")
	}
	// Dot segments, escaped or not, would let a path climb out of an
	// allowlisted base URL's prefix on an upstream that normalises it.
	raw, _, _ := strings.Cut(p, "?")
	// Path parameters, backslashes and escaped percent signs, slashes or
	// backslashes are refused outright: upstreams differ in how they read
	// them (/api/..;/admin, /a\..\x, %252e%252e), so none may hide a climb.
	low := strings.ToLower(raw)
	for _, bad := range []string{";", "\\", "%25", "%2f", "%5c"} {
		if strings.Contains(low, bad) {
			return fmt.Errorf("must not contain %q", bad)
		}
	}
	for _, seg := range strings.Split(raw, "/") {
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return errors.New("has an invalid escape")
		}
		for _, part := range strings.Split(dec, "/") {
			if part == "." || part == ".." {
				return errors.New("must not contain . or .. segments")
			}
		}
	}
	return nil
}

func validToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
		if !ok {
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
