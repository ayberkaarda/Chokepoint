package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRetryAndHedgeParse(t *testing.T) {
	doc := `
routes:
  - match: { path_prefix: /a }
    upstream: http://a:1
    retry: { attempts: 3, budget_ratio: 0.1, min_per_second: 5, on: [connect_error, 502, 503], backoff: 10ms }
    hedge: { after: p95, max_extra: 1, budget_ratio: 0.05, min_delay: 2ms, max_delay: 500ms }
  - match: { path_prefix: /b }
    upstream: http://a:1
    retry: { attempts: 2, budget_ratio: 0.2 }
    hedge: { after: 40ms }
`
	cfg, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	r := cfg.Routes[0].Retry
	if r.Attempts != 3 || r.BudgetRatio != 0.1 || r.MinPerSecond != 5 || r.Backoff != 10*time.Millisecond ||
		!slices.Equal(r.On, []string{"connect_error", "502", "503"}) {
		t.Errorf("retry = %+v", r)
	}
	if s := cfg.Routes[0].Hedge.Settings(); s.Quantile != 0.95 || s.Fixed != 0 || s.MaxExtra != 1 ||
		s.BudgetRatio != 0.05 || s.MinDelay != 2*time.Millisecond || s.MaxDelay != 500*time.Millisecond {
		t.Errorf("hedge settings = %+v", s)
	}
	if got := cfg.Routes[1].Retry.Conditions(); !slices.Equal(got, DefaultRetryOn) {
		t.Errorf("default conditions = %v", got)
	}
	if s := cfg.Routes[1].Hedge.Settings(); s.Fixed != 40*time.Millisecond || s.Quantile != 0 ||
		s.BudgetRatio != DefaultHedgeBudget || s.MaxExtra != 1 || s.MaxDelay != DefaultHedgeMaxDelay {
		t.Errorf("hedge defaults = %+v", s)
	}
	// JSON with numeric status codes decodes the same way.
	j := `{"routes":[{"match":{"path_prefix":"/a"},"upstream":"http://a:1","retry":{"attempts":2,"budget_ratio":0.1,"on":["connect_error",503]}}]}`
	cfg, err = Parse(strings.NewReader(j))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Routes[0].Retry.On; !slices.Equal(got, []string{"connect_error", "503"}) {
		t.Errorf("JSON on = %v", got)
	}
}

func TestRetryAndHedgeValidation(t *testing.T) {
	for name, c := range map[string]struct{ policy, want string }{
		"one attempt":        {"retry: {attempts: 1, budget_ratio: 0.1}", "retry.attempts"},
		"too many attempts":  {"retry: {attempts: 9, budget_ratio: 0.1}", "retry.attempts"},
		"no budget":          {"retry: {attempts: 2}", "retry.budget_ratio"},
		"budget above one":   {"retry: {attempts: 2, budget_ratio: 1.5}", "retry.budget_ratio"},
		"NaN budget":         {"retry: {attempts: 2, budget_ratio: .nan}", "retry.budget_ratio"},
		"negative reserve":   {"retry: {attempts: 2, budget_ratio: 0.1, min_per_second: -1}", "retry.min_per_second"},
		"huge reserve":       {"retry: {attempts: 2, budget_ratio: 0.1, min_per_second: 5000}", "retry.min_per_second"},
		"4xx condition":      {"retry: {attempts: 2, budget_ratio: 0.1, on: [429]}", "retry.on"},
		"unknown condition":  {"retry: {attempts: 2, budget_ratio: 0.1, on: [reset]}", "retry.on"},
		"long backoff":       {"retry: {attempts: 2, budget_ratio: 0.1, backoff: 1m}", "retry.backoff"},
		"no after":           {"hedge: {max_extra: 1}", "hedge.after"},
		"low percentile":     {"hedge: {after: p10}", "hedge.after"},
		"bad percentile":     {"hedge: {after: pxx}", "hedge.after"},
		"zero duration":      {"hedge: {after: 0s}", "hedge.after"},
		"long duration":      {"hedge: {after: 2m}", "hedge.after"},
		"too many extra":     {"hedge: {after: p95, max_extra: 3}", "hedge.max_extra"},
		"hedge budget":       {"hedge: {after: p95, budget_ratio: 2}", "hedge.budget_ratio"},
		"min above max":      {"hedge: {after: p95, min_delay: 2s, max_delay: 1s}", "hedge.min_delay"},
		"delay out of range": {"hedge: {after: p95, max_delay: 2m}", "hedge.min_delay and hedge.max_delay"},
	} {
		doc := "routes:\n  - match: {path_prefix: /a}\n    upstream: http://a:1\n    " + c.policy + "\n"
		_, err := Parse(strings.NewReader(doc))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
	}
}

func TestRetryHedgeEqual(t *testing.T) {
	a := &Retry{Attempts: 2, BudgetRatio: 0.1, On: []string{"502"}}
	b := &Retry{Attempts: 2, BudgetRatio: 0.1, On: []string{"502"}}
	if !a.Equal(b) || a.Equal(nil) || !(*Retry)(nil).Equal(nil) {
		t.Error("Retry.Equal")
	}
	b.On = []string{"503"}
	if a.Equal(b) {
		t.Error("Retry.Equal ignores On")
	}
	h := &Hedge{After: "p95"}
	if !h.Equal(&Hedge{After: "p95"}) || h.Equal(&Hedge{After: "p99"}) || h.Equal(nil) {
		t.Error("Hedge.Equal")
	}
}
