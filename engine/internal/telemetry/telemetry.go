// Package telemetry wires OpenTelemetry traces and metrics over OTLP/HTTP and
// provides a JSON slog logger that stamps the active trace id.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// EndpointEnv names the variable holding the OTLP/HTTP collector base URL.
const EndpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"

// Span size limits. Request data a client chooses (path, Host, User-Agent)
// ends up in span attributes and stays in memory until the span is exported,
// so every span is bounded whatever the client sends: span attribute values
// are cut to MaxSpanAttrLen bytes and attributes, events and links are
// counted. The SDK does not shorten event and link attribute values; callers
// keep those to MaxSpanAttrLen (the proxy cuts error messages itself).
// OTEL_SPAN_* and OTEL_ATTRIBUTE_* variables do not lift these limits.
const (
	MaxSpanAttrLen     = 1024
	MaxSpanAttrs       = 32
	MaxSpanEvents      = 24
	MaxEventAttrs      = 4
	MaxSpanLinks       = 4
	MaxLinkAttrs       = 2
	MaxExportBatchSize = 100
	// MaxSpanBytes bounds the attribute values one span can hold.
	MaxSpanBytes = MaxSpanAttrLen * (MaxSpanAttrs + MaxSpanEvents*MaxEventAttrs + MaxSpanLinks*MaxLinkAttrs)
	// CollectorRequestLimit is the OpenTelemetry Collector's default
	// max_request_body_size for OTLP/HTTP. A batch of MaxExportBatchSize
	// spans of at most MaxSpanBytes each (about 13.3 MiB) stays below it, so
	// one large span cannot get a whole batch of other spans refused.
	CollectorRequestLimit = 20 << 20
)

// SpanLimits returns the limits every span of the tracer provider gets.
func SpanLimits() sdktrace.SpanLimits {
	return sdktrace.SpanLimits{
		AttributeValueLengthLimit:   MaxSpanAttrLen,
		AttributeCountLimit:         MaxSpanAttrs,
		EventCountLimit:             MaxSpanEvents,
		AttributePerEventCountLimit: MaxEventAttrs,
		LinkCountLimit:              MaxSpanLinks,
		AttributePerLinkCountLimit:  MaxLinkAttrs,
	}
}

func newTracerProvider(opts ...sdktrace.TracerProviderOption) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(append(opts, sdktrace.WithRawSpanLimits(SpanLimits()))...)
}

// ShutdownFunc flushes and stops the providers.
type ShutdownFunc func(context.Context) error

// Setup installs global tracer and meter providers exporting over OTLP/HTTP to
// the endpoint in OTEL_EXPORTER_OTLP_ENDPOINT. When the variable is empty the
// global no-op providers stay in place and the returned shutdown does nothing.
// The exporters read the standard OTEL_EXPORTER_OTLP_* variables themselves.
func Setup(ctx context.Context, serviceName string) (ShutdownFunc, bool, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{}))

	if os.Getenv(EndpointEnv) == "" {
		return func(context.Context) error { return nil }, false, nil
	}
	if name := os.Getenv("OTEL_SERVICE_NAME"); name != "" {
		serviceName = name
	}
	// The service name is added schemaless: a schema URL here would have to match
	// the one resource.Default carries, which changes with every SDK release.
	res, err := resource.Merge(resource.Default(),
		resource.NewSchemaless(attribute.String("service.name", serviceName)))
	if err != nil {
		return nil, false, fmt.Errorf("telemetry resource: %w", err)
	}

	traceExp, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("trace exporter: %w", err)
	}
	tp := newTracerProvider(
		sdktrace.WithBatcher(traceExp, sdktrace.WithMaxExportBatchSize(MaxExportBatchSize)),
		sdktrace.WithResource(res))

	metricExp, err := otlpmetrichttp.New(ctx)
	if err != nil {
		_ = tp.Shutdown(ctx)
		return nil, false, fmt.Errorf("metric exporter: %w", err)
	}
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(5*time.Second))),
		sdkmetric.WithResource(res),
	)

	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)

	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, true, nil
}
