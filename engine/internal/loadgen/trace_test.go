package loadgen

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// A traced run has one run span and client spans for a sample of its
// requests, each the root of its own trace, linked to the run span, with
// its traceparent sent to the target.
func TestRunIsTraced(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	var mu sync.Mutex
	parents := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tp := r.Header.Get("Traceparent"); tp != "" {
			mu.Lock()
			parents[tp] = true
			mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	m, err := NewManager(Options{Self: strings.TrimPrefix(srv.URL, "http://"), Tracer: tp})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = m.Close(ctx)
	})
	rep := runToEnd(t, m, Scenario{
		Name: "traced", Path: "/t",
		Stages: []Stage{{Model: ModelOpen, Rate: 100, Duration: dur(1500 * time.Millisecond)}},
	})
	if rep.Summary.Sent != 150 {
		t.Fatalf("sent %d", rep.Summary.Sent)
	}

	var run sdktrace.ReadOnlySpan
	var reqs []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		switch {
		case s.Name() == "loadgen run":
			run = s
		case s.SpanKind() == trace.SpanKindClient:
			reqs = append(reqs, s)
		}
	}
	if run == nil {
		t.Fatal("no run span")
	}
	// Two wall-clock seconds at most are touched, three at worst.
	if len(reqs) == 0 || len(reqs) > 3*TracedPerSecond {
		t.Fatalf("%d request spans, want 1 to %d", len(reqs), 3*TracedPerSecond)
	}
	for _, s := range reqs {
		if s.Parent().IsValid() {
			t.Error("a request span is not a root")
		}
		if len(s.Links()) != 1 || s.Links()[0].SpanContext.SpanID() != run.SpanContext().SpanID() {
			t.Error("a request span does not link to the run span")
		}
		want := "00-" + s.SpanContext().TraceID().String() + "-" + s.SpanContext().SpanID().String() + "-01"
		mu.Lock()
		ok := parents[want]
		mu.Unlock()
		if !ok {
			t.Errorf("traceparent %s not seen by the target", want)
		}
	}
	// Every request carries a traceparent: the sampled ones with flag 01,
	// the others with flag 00 so the proxy does not record them either.
	mu.Lock()
	defer mu.Unlock()
	sampled := 0
	for tp := range parents {
		if strings.HasSuffix(tp, "-01") {
			sampled++
		} else if !strings.HasSuffix(tp, "-00") {
			t.Errorf("traceparent %q", tp)
		}
	}
	if len(parents) != 150 || sampled != len(reqs) {
		t.Errorf("target saw %d traceparents (%d sampled) for 150 requests and %d spans", len(parents), sampled, len(reqs))
	}
}

// The per-second cap is exact under contention and starts over each second.
func TestSampleCapIsExact(t *testing.T) {
	rt := &runTracer{}
	for sec := int64(100); sec < 103; sec++ {
		var wg sync.WaitGroup
		var got atomic.Int64
		for range 64 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					if rt.sampleAt(sec) {
						got.Add(1)
					}
				}
			}()
		}
		wg.Wait()
		if got.Load() != TracedPerSecond {
			t.Errorf("second %d: %d sampled, want %d", sec, got.Load(), TracedPerSecond)
		}
	}
	if rt.sampleAt(101) {
		t.Error("a stale second was sampled after a later one")
	}
}

func TestRunSpanPathHasNoQuery(t *testing.T) {
	if got := pathOnly("/reports?token=s3cr3t"); got != "/reports" {
		t.Errorf("pathOnly = %q", got)
	}
}

func TestRunNotTracedWithoutProvider(t *testing.T) {
	var mu sync.Mutex
	seen := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Traceparent") != "" {
			mu.Lock()
			seen++
			mu.Unlock()
		}
	}))
	t.Cleanup(srv.Close)
	m := newManager(t, srv, Limits{})
	runToEnd(t, m, Scenario{Path: "/t", Stages: []Stage{{Model: ModelOpen, Rate: 50, Duration: dur(time.Second)}}})
	mu.Lock()
	defer mu.Unlock()
	if seen != 0 {
		t.Errorf("%d requests carried a traceparent without tracing", seen)
	}
}
