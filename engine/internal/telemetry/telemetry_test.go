package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"
)

func TestLoggerAddsTraceID(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(&buf, slog.LevelInfo, "test")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	log.With("k", "v").InfoContext(ctx, "hello")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("log line is not JSON: %v: %s", err, buf.String())
	}
	if rec["trace_id"] != sc.TraceID().String() {
		t.Errorf("trace_id = %v, want %s", rec["trace_id"], sc.TraceID())
	}
	if rec["service"] != "test" || rec["k"] != "v" || rec["msg"] != "hello" {
		t.Errorf("record = %v", rec)
	}
}

func TestLoggerWithoutSpan(t *testing.T) {
	var buf bytes.Buffer
	NewLogger(&buf, slog.LevelInfo, "test").InfoContext(context.Background(), "plain")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec["trace_id"]; ok {
		t.Errorf("unexpected trace_id in %v", rec)
	}
}

func TestSetupDisabledWithoutEndpoint(t *testing.T) {
	t.Setenv(EndpointEnv, "")
	shutdown, enabled, err := Setup(context.Background(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Error("telemetry enabled without endpoint")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Error(err)
	}
}

func TestSetupEnabledWithEndpoint(t *testing.T) {
	// Nothing listens on port 1; exporters connect lazily, so Setup must still succeed.
	t.Setenv(EndpointEnv, "http://127.0.0.1:1")
	t.Setenv("OTEL_SERVICE_NAME", "setup-test")
	prevTP, prevMP := otel.GetTracerProvider(), otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
	})

	shutdown, enabled, err := Setup(context.Background(), "test")
	if err != nil {
		t.Fatalf("Setup with endpoint: %v", err)
	}
	if !enabled {
		t.Error("telemetry not enabled with endpoint set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = shutdown(ctx) // export to the closed port fails; only startup matters here
}

func TestRequestMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = mp.Shutdown(context.Background()) }()

	m, err := NewRequestMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	m.Record(context.Background(), "/orders", 200, 20*time.Millisecond)
	m.Record(context.Background(), "/orders", 503, time.Second)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			found[md.Name] = true
			switch d := md.Data.(type) {
			case metricdata.Sum[int64]:
				if len(d.DataPoints) != 2 {
					t.Errorf("%s: %d series, want 2 (one per code)", md.Name, len(d.DataPoints))
				}
			case metricdata.Histogram[float64]:
				if md.Unit != "s" || len(d.DataPoints) != 1 || d.DataPoints[0].Count != 2 {
					t.Errorf("%s: unit %q, points %+v", md.Name, md.Unit, d.DataPoints)
				}
			}
		}
	}
	if !found[RequestsMetric] || !found[DurationMetric] {
		t.Errorf("metrics found = %v", found)
	}
}

func TestPruneDropsRemovedRoutes(t *testing.T) {
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
	defer func() { _ = mp.Shutdown(context.Background()) }()
	m, err := NewRequestMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	pm, err := NewPolicyMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"/a", "/b"} {
		m.Record(context.Background(), r, 200, time.Millisecond)
		pm.Rejected(context.Background(), r)
		pm.FaultInjected(context.Background(), r, "delay")
	}
	keep := func(r string) bool { return r == "/a" }
	m.Prune(keep)
	pm.Prune(keep)

	routes := map[string]bool{}
	m.attrs.Range(func(k, _ any) bool { routes[k.(attrKey).route] = true; return true })
	if !routes["/a"] || routes["/b"] {
		t.Errorf("request metric cache routes = %v, want only /a", routes)
	}
	if _, ok := pm.attrs.Load("/b"); ok {
		t.Error("policy metric cache still holds /b")
	}
	if _, ok := pm.attrs.Load("/a"); !ok {
		t.Error("policy metric cache lost /a")
	}
	if _, ok := pm.faultAttrs.Load(faultKey{"/b", "delay"}); ok {
		t.Error("fault metric cache still holds /b")
	}
	if _, ok := pm.faultAttrs.Load(faultKey{"/a", "delay"}); !ok {
		t.Error("fault metric cache lost /a")
	}
	var nilM *RequestMetrics
	nilM.Prune(keep) // must not panic
}
