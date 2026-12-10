package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// ReloadSpec describes a rule-change loop against the admin API.
type ReloadSpec struct {
	// Admin is the admin API base URL, such as http://proxy:8081.
	Admin string
	// Token is sent as a bearer token when set.
	Token string
	// Every is the period between two rule changes.
	Every time.Duration
	// Docs are the rule documents PUT in turn.
	Docs [][]byte
	// Probe, when set, is a data-plane URL requested right after every
	// applied change; its status must equal Expect[i] for Docs[i], which
	// proves the proxy really switched to that rule set.
	Probe  string
	Expect []int
	// ProbeClient sends the probes (the admin client when nil).
	ProbeClient *http.Client
}

// ReloadResult summarises a rule-change loop.
type ReloadResult struct {
	Applied   int64 `json:"reloads_applied"`
	Conflicts int64 `json:"reloads_conflicted"`
	// Failed counts other answers and transport errors.
	Failed       int64   `json:"reloads_failed"`
	FirstVersion int     `json:"first_version"`
	LastVersion  int     `json:"last_version"`
	MaxPutMs     float64 `json:"max_put_ms"`
	LastError    string  `json:"last_error,omitempty"`
	// ProbeMatched and ProbeMismatched count probes whose status did and did
	// not show the rule set just applied.
	ProbeMatched    int64  `json:"probe_matched"`
	ProbeMismatched int64  `json:"probe_mismatched"`
	ProbeError      string `json:"probe_error,omitempty"`
}

// RunReloads PUTs spec.Docs in turn every spec.Every until ctx ends. It
// tracks the current version from the ETag of each answer (a 409 carries the
// current one too), so every PUT names the version it replaces.
func RunReloads(ctx context.Context, client *http.Client, spec ReloadSpec) ReloadResult {
	var res ReloadResult
	if len(spec.Docs) == 0 || spec.Every <= 0 {
		return res
	}
	etag, err := currentETag(ctx, client, spec)
	if err != nil {
		res.Failed++
		res.LastError = err.Error()
		return res
	}
	res.FirstVersion = versionOf(etag)
	t := time.NewTicker(spec.Every)
	defer t.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			res.LastVersion = versionOf(etag)
			return res
		case <-t.C:
		}
		start := time.Now()
		code, tag, err := put(ctx, client, spec, etag, spec.Docs[i%len(spec.Docs)])
		res.MaxPutMs = max(res.MaxPutMs, float64(time.Since(start).Microseconds())/1000)
		switch {
		case err != nil && ctx.Err() != nil:
		case err != nil:
			res.Failed++
			res.LastError = err.Error()
		case code == http.StatusOK:
			res.Applied++
			etag = tag
			if spec.Probe != "" && len(spec.Expect) > 0 {
				probe(ctx, spec, i, &res)
			}
		case code == http.StatusConflict:
			res.Conflicts++
			etag = tag
		default:
			res.Failed++
			res.LastError = fmt.Sprintf("PUT /rules: status %d", code)
		}
	}
}

func authorize(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

func currentETag(ctx context.Context, client *http.Client, spec ReloadSpec) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(spec.Admin, "/")+"/rules", http.NoBody)
	if err != nil {
		return "", err
	}
	authorize(req, spec.Token)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") == "" {
		return "", fmt.Errorf("GET /rules: status %d", resp.StatusCode)
	}
	return resp.Header.Get("ETag"), nil
}

func put(ctx context.Context, client *http.Client, spec ReloadSpec, etag string, doc []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(spec.Admin, "/")+"/rules", bytes.NewReader(doc))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/yaml")
	req.Header.Set("If-Match", etag)
	authorize(req, spec.Token)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header.Get("ETag"), nil
}

func versionOf(etag string) int {
	var n int
	_, _ = fmt.Sscanf(strings.Trim(etag, `"`), "%d", &n)
	return n
}

// RouteCounts is the proxy's own view of one route, read from the admin API.
type RouteCounts struct {
	Count  int64            `json:"count"`
	Errors int64            `json:"errors"`
	Codes  map[string]int64 `json:"codes"`
}

// FetchRouteStats reads GET /stats/routes/{route}?window=... from the admin API.
func FetchRouteStats(ctx context.Context, client *http.Client, admin, token, route string, window time.Duration) (RouteCounts, error) {
	var rc RouteCounts
	u := fmt.Sprintf("%s/stats/routes/%s?window=%s", strings.TrimRight(admin, "/"), strings.ReplaceAll(route, "/", "%2F"), window)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return rc, err
	}
	authorize(req, token)
	resp, err := client.Do(req)
	if err != nil {
		return rc, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return rc, fmt.Errorf("GET %s: status %d", u, resp.StatusCode)
	}
	return rc, json.NewDecoder(resp.Body).Decode(&rc)
}

// WatchResult summarises a WebSocket stats subscription.
type WatchResult struct {
	Frames int64 `json:"ws_frames"`
	// Versions counts distinct rules_version values seen in frames.
	Versions int    `json:"ws_rule_versions_seen"`
	WSError  string `json:"ws_error,omitempty"`
}

// Watch reads stats frames from the admin /ws endpoint until ctx ends.
func Watch(ctx context.Context, admin, token string) WatchResult {
	var res WatchResult
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	u := "ws" + strings.TrimPrefix(strings.TrimRight(admin, "/"), "http") + "/ws"
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: h})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		res.WSError = err.Error()
		return res
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(4 << 20)
	seen := map[int]bool{}
	for {
		_, msg, err := c.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				res.WSError = err.Error()
			}
			break
		}
		res.Frames++
		var f struct {
			RulesVersion int `json:"rules_version"`
		}
		if json.Unmarshal(msg, &f) == nil {
			seen[f.RulesVersion] = true
		}
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	res.Versions = len(seen)
	return res
}

// probe requests spec.Probe once and checks the status against the one
// expected for the document applied in round i.
func probe(ctx context.Context, spec ReloadSpec, i int, res *ReloadResult) {
	client := spec.ProbeClient
	if client == nil {
		client = http.DefaultClient
	}
	want := spec.Expect[i%len(spec.Expect)]
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.Probe, http.NoBody)
	if err != nil {
		res.ProbeMismatched++
		res.ProbeError = err.Error()
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			res.ProbeMismatched++
			res.ProbeError = err.Error()
		}
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode == want {
		res.ProbeMatched++
		return
	}
	res.ProbeMismatched++
	res.ProbeError = fmt.Sprintf("round %d: probe status %d, want %d", i, resp.StatusCode, want)
}
