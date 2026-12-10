package telemetry

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Policy metric names (Prometheus form, see RequestsMetric).
const (
	RateLimitRejectedMetric     = "chokepoint_ratelimit_rejected_total"
	RateLimitBackendErrorMetric = "chokepoint_ratelimit_backend_errors_total"
	// BreakerStateMetric is labelled with the route name, which is its path
	// prefix. Two routes that share a prefix but differ in methods report
	// under the same label, and the exporter keeps one of the two values.
	BreakerStateMetric = "chokepoint_breaker_state"
	// FaultsInjectedMetric counts injected faults by route and type (delay,
	// status, drop).
	FaultsInjectedMetric = "chokepoint_faults_injected_total"
)

// BreakerStates reports the current breaker state of every live route
// (0 closed, 1 open, 2 half-open) by calling yield once per route.
type BreakerStates func(yield func(route string, state int64))

// PolicyMetrics records rate limiter and circuit breaker activity.
type PolicyMetrics struct {
	rejected      metric.Int64Counter
	backendErrors metric.Int64Counter
	faults        metric.Int64Counter
	attrs         sync.Map // route -> metric.MeasurementOption
	faultAttrs    sync.Map // faultKey -> metric.MeasurementOption
	states        atomic.Pointer[BreakerStates]
}

// NewPolicyMetrics creates the instruments on mp, or the global meter
// provider when mp is nil.
func NewPolicyMetrics(mp metric.MeterProvider) (*PolicyMetrics, error) {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m := mp.Meter("github.com/ayberkaarda/chokepoint/engine")
	rejected, err := m.Int64Counter(RateLimitRejectedMetric,
		metric.WithDescription("Requests rejected with 429 by the rate limiter, by route."))
	if err != nil {
		return nil, err
	}
	backendErrors, err := m.Int64Counter(RateLimitBackendErrorMetric,
		metric.WithDescription("Rate limit checks the shared backend (Redis) could not answer; each was decided by the replica-local fallback limiter."))
	if err != nil {
		return nil, err
	}
	faults, err := m.Int64Counter(FaultsInjectedMetric,
		metric.WithDescription("Faults injected into requests, by route and type (delay, status, drop)."))
	if err != nil {
		return nil, err
	}
	pm := &PolicyMetrics{rejected: rejected, backendErrors: backendErrors, faults: faults}
	// Observed at collection time from the live routes only, so a removed
	// route stops being reported instead of keeping its last value.
	_, err = m.Int64ObservableGauge(BreakerStateMetric,
		metric.WithDescription("Circuit breaker state by route: 0 closed, 1 open, 2 half-open."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if fn := pm.states.Load(); fn != nil {
				(*fn)(func(route string, state int64) {
					o.Observe(state, metric.WithAttributeSet(attribute.NewSet(attribute.String("route", route))))
				})
			}
			return nil
		}))
	if err != nil {
		return nil, err
	}
	return pm, nil
}

// SetBreakerStates installs the source of the breaker state gauge.
func (m *PolicyMetrics) SetBreakerStates(fn BreakerStates) {
	if m != nil {
		m.states.Store(&fn)
	}
}

// Rejected counts one request rejected by the rate limiter of route.
func (m *PolicyMetrics) Rejected(ctx context.Context, route string) {
	if m != nil {
		m.rejected.Add(ctx, 1, m.option(route))
	}
}

// BackendError counts one rate limit check that Redis could not answer (it
// was decided by the local fallback).
func (m *PolicyMetrics) BackendError(ctx context.Context) {
	if m != nil {
		m.backendErrors.Add(ctx, 1)
	}
}

type faultKey struct{ route, typ string }

// FaultInjected counts one fault of type typ injected into a request on route.
func (m *PolicyMetrics) FaultInjected(ctx context.Context, route, typ string) {
	if m == nil {
		return
	}
	k := faultKey{route: route, typ: typ}
	o, ok := m.faultAttrs.Load(k)
	if !ok {
		o, _ = m.faultAttrs.LoadOrStore(k, metric.WithAttributeSet(attribute.NewSet(
			attribute.String("route", route), attribute.String("type", typ))))
	}
	m.faults.Add(ctx, 1, o.(metric.MeasurementOption))
}

func (m *PolicyMetrics) option(route string) metric.MeasurementOption {
	if o, ok := m.attrs.Load(route); ok {
		return o.(metric.MeasurementOption)
	}
	o, _ := m.attrs.LoadOrStore(route, metric.WithAttributeSet(attribute.NewSet(attribute.String("route", route))))
	return o.(metric.MeasurementOption)
}

// Prune drops the cached attribute options of every route for which keep
// returns false; see RequestMetrics.Prune.
func (m *PolicyMetrics) Prune(keep func(route string) bool) {
	if m == nil {
		return
	}
	m.attrs.Range(func(k, _ any) bool {
		if !keep(k.(string)) {
			m.attrs.Delete(k)
		}
		return true
	})
	m.faultAttrs.Range(func(k, _ any) bool {
		if !keep(k.(faultKey).route) {
			m.faultAttrs.Delete(k)
		}
		return true
	})
}
