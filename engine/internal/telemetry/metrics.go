package telemetry

import (
	"context"
	"strconv"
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
	routeAttr := attribute.String("route", route)
	m.requests.Add(ctx, 1, metric.WithAttributes(routeAttr, attribute.String("code", strconv.Itoa(code))))
	m.duration.Record(ctx, d.Seconds(), metric.WithAttributes(routeAttr))
}
