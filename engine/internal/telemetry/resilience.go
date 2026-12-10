package telemetry

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Retry and hedging metric names (Prometheus form, see RequestsMetric).
const (
	// RetriesMetric counts retries sent, by route and reason (connect_error
	// or the status code that made the attempt retryable).
	RetriesMetric = "chokepoint_retries_total"
	// HedgesMetric counts hedged attempts by route and outcome: won (its
	// response was the one returned), lost (it finished, but another
	// attempt's response was returned) or cancelled (still in flight when
	// another attempt won).
	HedgesMetric = "chokepoint_hedges_total"
	// BudgetExhaustedMetric counts retries and hedges the budget refused, by
	// route and kind (retry or hedge).
	BudgetExhaustedMetric = "chokepoint_retry_budget_exhausted_total"
)

// Hedge outcomes.
const (
	HedgeWon       = "won"
	HedgeLost      = "lost"
	HedgeCancelled = "cancelled"
)

// Budget kinds.
const (
	BudgetRetry = "retry"
	BudgetHedge = "hedge"
)

// ResilienceMetrics records retries, hedged requests and budget refusals.
// A nil *ResilienceMetrics records nothing.
type ResilienceMetrics struct {
	retries   metric.Int64Counter
	hedges    metric.Int64Counter
	exhausted metric.Int64Counter
	attrs     sync.Map // labelKey -> metric.MeasurementOption
}

type labelKey struct {
	metric      string
	route, name string
}

// NewResilienceMetrics creates the instruments on mp, or the global meter
// provider when mp is nil.
func NewResilienceMetrics(mp metric.MeterProvider) (*ResilienceMetrics, error) {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	m := mp.Meter("github.com/ayberkaarda/chokepoint/engine")
	retries, err := m.Int64Counter(RetriesMetric,
		metric.WithDescription("Retries sent to an upstream, by route and reason (connect_error or the status code)."))
	if err != nil {
		return nil, err
	}
	hedges, err := m.Int64Counter(HedgesMetric,
		metric.WithDescription("Hedged attempts sent to an upstream, by route and outcome (won, lost, cancelled)."))
	if err != nil {
		return nil, err
	}
	exhausted, err := m.Int64Counter(BudgetExhaustedMetric,
		metric.WithDescription("Retries and hedges refused by the route's budget, by route and kind (retry, hedge)."))
	if err != nil {
		return nil, err
	}
	return &ResilienceMetrics{retries: retries, hedges: hedges, exhausted: exhausted}, nil
}

// Retry counts one retry on route for reason.
func (m *ResilienceMetrics) Retry(ctx context.Context, route, reason string) {
	if m != nil {
		m.retries.Add(ctx, 1, m.option(RetriesMetric, route, "reason", reason))
	}
}

// Hedge counts one hedged attempt on route with outcome.
func (m *ResilienceMetrics) Hedge(ctx context.Context, route, outcome string) {
	if m != nil {
		m.hedges.Add(ctx, 1, m.option(HedgesMetric, route, "outcome", outcome))
	}
}

// BudgetExhausted counts one retry or hedge (kind) the budget refused.
func (m *ResilienceMetrics) BudgetExhausted(ctx context.Context, route, kind string) {
	if m != nil {
		m.exhausted.Add(ctx, 1, m.option(BudgetExhaustedMetric, route, "kind", kind))
	}
}

func (m *ResilienceMetrics) option(name, route, key, value string) metric.MeasurementOption {
	k := labelKey{metric: name, route: route, name: value}
	if o, ok := m.attrs.Load(k); ok {
		return o.(metric.MeasurementOption)
	}
	o, _ := m.attrs.LoadOrStore(k, metric.WithAttributeSet(attribute.NewSet(
		attribute.String("route", route), attribute.String(key, value))))
	return o.(metric.MeasurementOption)
}

// Prune drops the cached attribute options of every route for which keep
// returns false; see RequestMetrics.Prune.
func (m *ResilienceMetrics) Prune(keep func(route string) bool) {
	if m == nil {
		return
	}
	m.attrs.Range(func(k, _ any) bool {
		if !keep(k.(labelKey).route) {
			m.attrs.Delete(k)
		}
		return true
	})
}
