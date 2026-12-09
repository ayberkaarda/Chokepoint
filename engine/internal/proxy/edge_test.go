package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/telemetry"
)

// fallbackProxy returns a proxy that sends everything to target, plus a reader for its metrics.
func fallbackProxy(t *testing.T, target string, tr http.RoundTripper) (*Proxy, *sdkmetric.ManualReader) {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := telemetry.NewRequestMetrics(mp)
	if err != nil {
		t.Fatal(err)
	}
	p := New(&config.Config{}, Options{Fallback: u, Metrics: m, Transport: tr})
	t.Cleanup(p.CloseIdleConnections)
	return p, reader
}

func recordedCodes(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	codes := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, md := range sm.Metrics {
			if sum, ok := md.Data.(metricdata.Sum[int64]); ok && md.Name == telemetry.RequestsMetric {
				for _, dp := range sum.DataPoints {
					v, _ := dp.Attributes.Value("code")
					codes[v.AsString()] += dp.Value
				}
			}
		}
	}
	return codes
}

func TestUpstreamHeaderTimeoutIs504(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)

	tr := NewTransport()
	tr.ResponseHeaderTimeout = 50 * time.Millisecond
	p, reader := fallbackProxy(t, up.URL, tr)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow", nil))
	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", rec.Code)
	}
	if codes := recordedCodes(t, reader); codes["504"] != 1 {
		t.Errorf("recorded codes = %v, want one 504", codes)
	}
}

func TestClientCancelRecorded499(t *testing.T) {
	entered := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	}))
	defer up.Close()
	p, reader := fallbackProxy(t, up.URL, nil)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-entered
		cancel()
	}()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx))

	codes := recordedCodes(t, reader)
	if codes["499"] != 1 || codes["502"] != 0 {
		t.Errorf("recorded codes = %v, want one 499 and no 502", codes)
	}
}

func TestForwardingDetails(t *testing.T) {
	type seen struct {
		rawURI, xff, te string
	}
	got := make(chan seen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- seen{rawURI: r.RequestURI, xff: r.Header.Get("X-Forwarded-For"), te: r.Header.Get("Te")}
		w.Header().Set("Trailer", "X-Checksum")
		_, _ = io.WriteString(w, "body")
		w.Header().Set("X-Checksum", "abc")
	}))
	defer up.Close()
	p, _ := fallbackProxy(t, up.URL, nil)
	front := httptest.NewServer(p)
	defer front.Close()

	req, _ := http.NewRequest(http.MethodGet, front.URL+"/files/a%2Fb", nil)
	req.Header.Add("X-Forwarded-For", "10.0.0.1")
	req.Header.Add("X-Forwarded-For", "10.0.0.2")
	req.Header.Set("Te", "trailers")
	client := front.Client()
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	s := <-got
	if s.rawURI != "/files/a%2Fb" {
		t.Errorf("upstream request URI = %q, want the escaped path kept", s.rawURI)
	}
	if s.xff != "10.0.0.1, 10.0.0.2, 127.0.0.1" {
		t.Errorf("X-Forwarded-For = %q", s.xff)
	}
	if s.te != "trailers" {
		t.Errorf("Te = %q, want trailers", s.te)
	}
	if string(body) != "body" || resp.Trailer.Get("X-Checksum") != "abc" {
		t.Errorf("body %q, trailer %v", body, resp.Trailer)
	}
}
