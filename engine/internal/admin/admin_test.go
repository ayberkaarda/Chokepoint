package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

func TestHealthz(t *testing.T) {
	h := Handler(func() *config.Config { return &config.Config{} })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["status"] != "ok" {
		t.Errorf("body = %s (%v)", rec.Body, err)
	}
}

func TestRules(t *testing.T) {
	cfg := &config.Config{Version: 7}
	rec := httptest.NewRecorder()
	Handler(func() *config.Config { return cfg }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rules", nil))
	var got config.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Version != 7 {
		t.Errorf("rules = %s (%v)", rec.Body, err)
	}
}
