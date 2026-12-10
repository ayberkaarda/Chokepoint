package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// An upstream cannot make its answer look like an injected fault.
func TestUpstreamFaultHeaderIsStripped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(FaultHeader, "status")
		w.Header().Set("X-Other", "kept")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()
	target, _ := url.Parse(up.URL)
	p := New(&config.Config{}, Options{Fallback: target})
	defer p.CloseIdleConnections()
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("X-Other") != "kept" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	if v := rec.Header().Values(FaultHeader); len(v) != 0 {
		t.Errorf("upstream fault header forwarded: %v", v)
	}
}
