package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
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

// The tracer provider Setup builds caps every span attribute value and the
// number of attributes, events and event attributes, whatever its callers set.
func TestTracerProviderLimitsSpanSize(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := newTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	big := strings.Repeat("A", 1<<20)
	_, span := tp.Tracer("t").Start(context.Background(), "s")
	for i := range 200 {
		span.SetAttributes(attribute.String(fmt.Sprintf("a%d", i), big))
		// Event attribute values are not shortened by the SDK: callers keep
		// them short (the proxy cuts error messages itself).
		short := strings.Repeat("e", MaxSpanAttrLen)
		span.AddEvent("e", trace.WithAttributes(
			attribute.String("x1", short), attribute.String("x2", short), attribute.String("x3", short),
			attribute.String("x4", short), attribute.String("x5", short)))
	}
	span.End()
	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans", len(spans))
	}
	size := 0
	for _, kv := range spans[0].Attributes {
		size += len(kv.Value.String())
	}
	for _, e := range spans[0].Events {
		for _, kv := range e.Attributes {
			size += len(kv.Value.String())
		}
	}
	t.Logf("retained attribute bytes of one span: %d (%d attributes, %d events)", size, len(spans[0].Attributes), len(spans[0].Events))
	if size > MaxSpanBytes {
		t.Fatalf("a span holds %d attribute bytes, want at most %d", size, MaxSpanBytes)
	}
	if MaxExportBatchSize*MaxSpanBytes > CollectorRequestLimit {
		t.Fatalf("a full batch may hold %d bytes, over the collector's %d", MaxExportBatchSize*MaxSpanBytes, CollectorRequestLimit)
	}
}
