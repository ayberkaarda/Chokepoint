package telemetry

import (
	"context"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Instrument names already carry the Prometheus suffixes, so the collector's
// Prometheus exporter yields exactly chokepoint_requests_total{route,code} and
// chokepoint_request_duration_seconds_bucket{route} whether or not it appends
// type and unit suffixes itself.
const (
	RequestsMetric = "chokepoint_requests_total"
	DurationMetric = "chokepoint_request_duration_seconds"
)

// DurationBuckets are histogram bounds in seconds, from 1 ms to 10 s.
var DurationBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// RequestMetrics records the golden per-route request metrics.
type RequestMetrics struct {
	requests metric.Int64Counter
	duration metric.Float64Histogram
	// attrs caches the attribute options per route and per route+code so the
	// hot path does not rebuild attribute sets on every request.
	attrs sync.Map // attrKey -> metric.MeasurementOption
}

type attrKey struct {
	route string
	code  int // 0 keys the route-only set used by the histogram
}

// NewRequestMetrics creates the instruments on the given meter provider, or the
// global one when mp is nil.
func NewRequestMetrics(mp metric.MeterProvider) (*RequestMetrics, error) {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m := mp.Meter("github.com/ayberkaarda/chokepoint/engine")
	requests, err := m.Int64Counter(RequestsMetric,
		metric.WithDescription("Requests handled by the proxy, by route and status code."))
	if err != nil {
		return nil, err
	}
	duration, err := m.Float64Histogram(DurationMetric,
		metric.WithDescription("Proxy request duration by route."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(DurationBuckets...))
	if err != nil {
		return nil, err
	}
	return &RequestMetrics{requests: requests, duration: duration}, nil
}

// Record adds one finished request.
func (m *RequestMetrics) Record(ctx context.Context, route string, code int, d time.Duration) {
	m.requests.Add(ctx, 1, m.option(route, code))
	m.duration.Record(ctx, d.Seconds(), m.option(route, 0))
}

// Count adds one finished exchange to the request counter without a duration
// sample; used for upgraded connections, whose lifetime is not a latency.
func (m *RequestMetrics) Count(ctx context.Context, route string, code int) {
	m.requests.Add(ctx, 1, m.option(route, code))
}

func (m *RequestMetrics) option(route string, code int) metric.MeasurementOption {
	k := attrKey{route: route, code: code}
	if o, ok := m.attrs.Load(k); ok {
		return o.(metric.MeasurementOption)
	}
	kv := []attribute.KeyValue{attribute.String("route", route)}
	if code != 0 {
		kv = append(kv, attribute.String("code", strconv.Itoa(code)))
	}
	o, _ := m.attrs.LoadOrStore(k, metric.WithAttributeSet(attribute.NewSet(kv...)))
	return o.(metric.MeasurementOption)
}

// Prune drops the cached attribute options of every route for which keep
// returns false. The cache is filled on demand from route labels, so without
// pruning it would grow with every route a hot reload ever introduced. Call
// it after a rule change with the routes still in force. A request still in
// flight on a removed route may add its entry back; the next Prune removes it.
func (m *RequestMetrics) Prune(keep func(route string) bool) {
	if m == nil {
		return
	}
	m.attrs.Range(func(k, _ any) bool {
		if !keep(k.(attrKey).route) {
			m.attrs.Delete(k)
		}
		return true
	})
}
