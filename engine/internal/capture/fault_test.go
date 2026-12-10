package capture

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFilterFault(t *testing.T) {
	delayed := &Entry{Fault: "delay"}
	both := &Entry{Fault: "delay,status"}
	clean := &Entry{}
	for _, tc := range []struct {
		q    string
		e    *Entry
		want bool
	}{
		{"fault:delay", delayed, true},
		{"fault:DELAY", delayed, true},
		{"fault:status", delayed, false},
		{"fault:status", both, true},
		{"fault:drop", both, false},
		{"fault:any", both, true},
		{"fault:any", clean, false},
		{"-fault:any", clean, true},
		{"fault:delay", clean, false},
	} {
		f, err := ParseFilter(tc.q)
		if err != nil {
			t.Fatalf("%q: %v", tc.q, err)
		}
		if got := f.Match(tc.e); got != tc.want {
			t.Errorf("%q on %q = %v, want %v", tc.q, tc.e.Fault, got, tc.want)
		}
	}
	if _, err := ParseFilter("fault:boom"); err == nil || !strings.Contains(err.Error(), "delay, status, drop or any") {
		t.Errorf("bad fault kind: %v", err)
	}
}

func TestSummaryCarriesUpstreamAndFault(t *testing.T) {
	e := Entry{ID: "1", Upstream: "orders", Fault: "drop", Status: 444}
	b, _ := json.Marshal(e.Summary())
	if !strings.Contains(string(b), `"upstream":"orders"`) || !strings.Contains(string(b), `"fault":"drop"`) {
		t.Errorf("summary %s", b)
	}
	b, _ = json.Marshal(e)
	var back Entry
	if err := json.Unmarshal(b, &back); err != nil || back.Fault != "drop" {
		t.Errorf("entry round trip: %v %+v", err, back)
	}
	b, _ = json.Marshal((&Entry{ID: "2"}).Summary())
	if strings.Contains(string(b), "fault") || strings.Contains(string(b), "upstream") {
		t.Errorf("empty fields not omitted: %s", b)
	}
}
