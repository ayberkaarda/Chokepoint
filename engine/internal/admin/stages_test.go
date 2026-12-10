package admin

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// /stats, /stats/routes/{route} and the /ws frame carry the stage counts and
// the breaker of each route; series points carry p95.
func TestStatsCarryStagesBreakerAndP95(t *testing.T) {
	f := newFixture(t, Options{Breakers: func(route string) (string, time.Duration, bool) {
		if route == "/orders" {
			return "open", 7 * time.Second, true
		}
		return "", 0, false
	}})
	f.stats.Record("/orders", http.StatusServiceUnavailable, time.Millisecond)
	f.stats.Note("/orders", stats.StageShed)
	f.stats.Note("/orders", stats.StageFaultDrop)
	f.clock.Advance(time.Second)

	for _, path := range []string{"/stats?window=10s", "/stats/routes/%2Forders?window=10s"} {
		resp, body := f.do(t, call{method: "GET", path: path})
		expect(t, resp, body, http.StatusOK)
		for _, want := range []string{
			`"stages":{"limited":0,"shed":1,"faults":{"delay":0,"status":0,"drop":1},"retries":0,"hedges":0}`,
			`"breaker":{"state":"open","retry_in_s":7}`,
		} {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s: missing %s in %s", path, want, body)
			}
		}
	}
	frame, err := f.api.frame()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(frame), `"breaker":{"state":"open","retry_in_s":7}`) || !strings.Contains(string(frame), `"shed":1`) {
		t.Errorf("frame %s", frame)
	}
	resp, body := f.do(t, call{method: "GET", path: "/stats/routes/%2Forders/series?seconds=5"})
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"p95_ms"`) {
		t.Errorf("series %s", body)
	}
}

// A rules document that does not decode or validate answers problems with
// field paths next to the details.
func TestRuleErrorsCarryFieldPaths(t *testing.T) {
	f := newFixture(t, Options{})
	resp, body := f.do(t, call{method: "POST", path: "/rules/validate",
		body: "routes:\n  - match: { path_prefix: /a }\n    upstream: http://a:1\n    rate_limt: { algo: token_bucket }\n"})
	expect(t, resp, body, http.StatusBadRequest)
	if !strings.Contains(string(body), `"problems":[{"path":"routes[0].rate_limt","message":"line 4: field rate_limt not found in type config.Route"}]`) {
		t.Errorf("decode error %s", body)
	}
	resp, body = f.do(t, call{method: "POST", path: "/rules/validate",
		body: "routes:\n  - match: { path_prefix: /a }\n    upstream: http://a:1\n    rate_limit: { algo: token_bucket, limit: 0, window: 1s }\n"})
	expect(t, resp, body, http.StatusUnprocessableEntity)
	if !strings.Contains(string(body), `{"path":"routes[0].rate_limit.limit","message":"routes[0]: rate_limit.limit must be positive"}`) {
		t.Errorf("validation error %s", body)
	}
}

// X-Chokepoint-Note accepts the RFC 8187 form for text beyond ASCII.
func TestNoteHeaderExtendedForm(t *testing.T) {
	f := newFixture(t, Options{})
	put := func(note string, ifMatch string) (*http.Response, []byte) {
		return f.do(t, call{method: "PUT", path: "/rules", body: rulesV1,
			header: map[string]string{"If-Match": ifMatch, NoteHeader: note}})
	}
	resp, body := put("UTF-8''kural%C4%B1%20g%C3%BCncelle", `"1"`)
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"kuralı güncelle"`) {
		t.Errorf("decoded note missing: %s", body)
	}
	resp, body = put("utf-8''plain", `"2"`) // case-insensitive prefix
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"plain"`) {
		t.Errorf("lower-case prefix: %s", body)
	}
	resp, body = put("limit 100%", `"3"`) // not the extended form: as it is
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"limit 100%"`) {
		t.Errorf("plain note: %s", body)
	}
	resp, body = put("utf-8'tr'kural%C4%B1", `"4"`) // a language tag is accepted
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"kuralı"`) {
		t.Errorf("language tag: %s", body)
	}
	for _, bad := range []string{"UTF-8''%ZZ", "UTF-8''%C3%28", "UTF-8''a%0D%0AX-Evil:%201", "UTF-8''%1B[31m", "UTF-8''x%E2%80%AEy", "UTF-8''%E2%81%A6", "UTF-8''%00", "UTF-8'no-closing-quote"} {
		resp, body = put(bad, `"4"`)
		expect(t, resp, body, http.StatusBadRequest)
	}
	// The 200-byte cap applies to the decoded text (2 bytes per "ı").
	long := strings.Repeat("%C4%B1", 150)
	resp, body = put("UTF-8''"+long, `"5"`)
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"`+strings.Repeat("ı", 100)+`"`) {
		t.Errorf("cap after decoding: %s", body)
	}
	resp, body = f.do(t, call{method: "POST", path: "/rules/rollback/4",
		header: map[string]string{"If-Match": `"6"`, NoteHeader: "UTF-8''geri%20al%C4%B1nd%C4%B1"}})
	expect(t, resp, body, http.StatusOK)
	if !strings.Contains(string(body), `"note":"geri alındı"`) {
		t.Errorf("rollback note: %s", body)
	}
}
