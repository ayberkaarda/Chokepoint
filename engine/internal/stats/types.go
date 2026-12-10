package stats

import (
	"encoding/json"
	"math"
	"time"
)

// Snapshot summarises one route over a trailing window.
type Snapshot struct {
	Route     string        `json:"route"`
	Window    time.Duration `json:"window_s"`
	Count     int64         `json:"count"`
	Errors    int64         `json:"errors"` // 5xx responses
	RPS       float64       `json:"rps"`
	ErrorRate float64       `json:"error_rate"`
	P50       time.Duration `json:"p50_ms"`
	P95       time.Duration `json:"p95_ms"`
	P99       time.Duration `json:"p99_ms"`
	Max       time.Duration `json:"max_ms"`
	// Buckets is a coarse latency histogram: only non-empty buckets, at most
	// 40, in ascending order.
	Buckets []Bucket `json:"buckets"`
	// Codes counts responses by status class: keys 1..5 for 1xx..5xx and 0
	// for statuses outside 100..599.
	Codes map[int]int64 `json:"codes"`
	// Stages counts the decisions of the chain stages in the window.
	Stages Stages `json:"stages"`
	// Breaker is the route's circuit breaker right now; nil when the route
	// has none. The stats engine leaves it empty: the admin API fills it.
	Breaker *Breaker `json:"breaker,omitempty"`
}

// Stage is a chain stage decision counted by Engine.Note.
type Stage int

// Stage decisions.
const (
	StageLimited     Stage = iota // refused with 429 by the rate limiter
	StageShed                     // refused with 503 by an open breaker
	StageFaultDelay               // delay fault injected
	StageFaultStatus              // status fault injected
	StageFaultDrop                // drop fault injected
	StageRetry                    // retry sent to the upstream
	StageHedge                    // hedged copy sent to the upstream
	numStages
)

// Stages counts stage decisions over a window.
type Stages struct {
	Limited int64       `json:"limited"`
	Shed    int64       `json:"shed"`
	Faults  FaultCounts `json:"faults"`
	Retries int64       `json:"retries"`
	Hedges  int64       `json:"hedges"`
}

// FaultCounts counts injected faults by type.
type FaultCounts struct {
	Delay  int64 `json:"delay"`
	Status int64 `json:"status"`
	Drop   int64 `json:"drop"`
}

func stagesOf(c *[numStages]int64) Stages {
	return Stages{
		Limited: c[StageLimited], Shed: c[StageShed],
		Faults:  FaultCounts{Delay: c[StageFaultDelay], Status: c[StageFaultStatus], Drop: c[StageFaultDrop]},
		Retries: c[StageRetry], Hedges: c[StageHedge],
	}
}

// Breaker is a circuit breaker's state as reported with a snapshot: closed,
// open or half_open, and while open the seconds until it lets probes through.
type Breaker struct {
	State    string  `json:"state"`
	RetryInS float64 `json:"retry_in_s"`
}

// Bucket is one display bucket: Count requests with latency below
// UpperBound and at or above the previous bucket's bound.
type Bucket struct {
	UpperBound time.Duration `json:"le_ms"`
	Count      int64         `json:"count"`
}

// Point is one second of a route's series.
type Point struct {
	Time   time.Time     `json:"time"`
	Count  int64         `json:"count"`
	Errors int64         `json:"errors"`
	P50    time.Duration `json:"p50_ms"`
	P95    time.Duration `json:"p95_ms"`
	P99    time.Duration `json:"p99_ms"`
}

// ms converts a duration to milliseconds, rounded to the microsecond.
func ms(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Microsecond)) / 1000
}

// MarshalJSON emits the bound as float milliseconds.
func (b Bucket) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		LeMs  float64 `json:"le_ms"`
		Count int64   `json:"count"`
	}{ms(b.UpperBound), b.Count})
}

// MarshalJSON emits latencies as float milliseconds.
func (p Point) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Time   time.Time `json:"time"`
		Count  int64     `json:"count"`
		Errors int64     `json:"errors"`
		P50Ms  float64   `json:"p50_ms"`
		P95Ms  float64   `json:"p95_ms"`
		P99Ms  float64   `json:"p99_ms"`
	}{p.Time, p.Count, p.Errors, ms(p.P50), ms(p.P95), ms(p.P99)})
}

// MarshalJSON emits the window in seconds, latencies as float milliseconds
// and status classes as "1xx".."5xx" plus "other".
func (s Snapshot) MarshalJSON() ([]byte, error) {
	codes := make(map[string]int64, len(s.Codes))
	for k, v := range s.Codes {
		codes[classKey(k)] += v
	}
	buckets := s.Buckets
	if buckets == nil {
		buckets = []Bucket{}
	}
	return json.Marshal(struct {
		Route     string           `json:"route"`
		WindowS   float64          `json:"window_s"`
		Count     int64            `json:"count"`
		Errors    int64            `json:"errors"`
		RPS       float64          `json:"rps"`
		ErrorRate float64          `json:"error_rate"`
		P50Ms     float64          `json:"p50_ms"`
		P95Ms     float64          `json:"p95_ms"`
		P99Ms     float64          `json:"p99_ms"`
		MaxMs     float64          `json:"max_ms"`
		Buckets   []Bucket         `json:"buckets"`
		Codes     map[string]int64 `json:"codes"`
		Stages    Stages           `json:"stages"`
		Breaker   *Breaker         `json:"breaker,omitempty"`
	}{
		Route:     s.Route,
		WindowS:   s.Window.Seconds(),
		Count:     s.Count,
		Errors:    s.Errors,
		RPS:       s.RPS,
		ErrorRate: s.ErrorRate,
		P50Ms:     ms(s.P50),
		P95Ms:     ms(s.P95),
		P99Ms:     ms(s.P99),
		MaxMs:     ms(s.Max),
		Buckets:   buckets,
		Codes:     codes,
		Stages:    s.Stages,
		Breaker:   s.Breaker,
	})
}

func classKey(class int) string {
	if class >= 1 && class <= 5 {
		return string(rune('0'+class)) + "xx"
	}
	return "other"
}
