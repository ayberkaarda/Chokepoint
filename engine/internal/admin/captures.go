package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/capture"
	"github.com/ayberkaarda/chokepoint/engine/internal/jsondiff"
	"github.com/ayberkaarda/chokepoint/engine/internal/proxy"
)

// Capture defaults for Options.
const (
	DefaultCaptureLimit  = 100
	MaxCaptureLimit      = 1000
	DefaultMaxEditBody   = 1 << 20 // bytes of a replay request (the edits)
	DefaultMaxReplays    = 4       // concurrent replays
	DefaultReplayTimeout = 30 * time.Second
	DefaultListBudget    = 250 * time.Millisecond // filter matching per GET /captures
)

// ignoredDiffHeaders differ on every response and would only add noise.
var ignoredDiffHeaders = []string{"Date"}

// replayStripped are request headers a replay never copies from the
// captured request: they describe the original connection or framing, and
// the proxy sets or recomputes them.
var replayStripped = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding",
	"Upgrade", "Content-Length", "Expect", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	"X-Forwarded-Port", "X-Forwarded-Prefix", "Forwarded",
}

// replayForbidden are headers an edit may not set: Host is fixed (a replay
// always goes through this proxy's routing table), the forwarding headers
// are the proxy's to set (an edit could otherwise spoof the client address
// to the upstream and to an IP-keyed limiter), and the rest are framing and
// connection headers the proxy manages.
var replayForbidden = []string{
	"Host", "Connection", "Proxy-Connection", "Keep-Alive", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Content-Length", "Expect", "Forwarded",
}

func forbiddenEdit(name string) bool {
	return slices.ContainsFunc(replayForbidden, func(f string) bool { return strings.EqualFold(f, name) }) ||
		strings.HasPrefix(strings.ToLower(name), "x-forwarded-")
}

// captureRoutes registers the capture endpoints; state-changing ones are
// guarded against foreign browser origins.
func (a *API) captureRoutes() {
	open := a.mux.HandleFunc
	guarded := func(pattern string, h http.HandlerFunc) { a.mux.Handle(pattern, a.guard(h)) }
	open("GET /captures", a.listCaptures)
	guarded("DELETE /captures", a.clearCaptures)
	open("GET /captures/{id}", a.getCapture)
	guarded("POST /captures/{id}/replay", a.replayCapture)
	open("GET /captures/{a}/diff/{b}", a.diffCaptures)
}

// captures returns the store, answering 404 when capture is off.
func (a *API) captures(w http.ResponseWriter) (*capture.Store, bool) {
	if a.opts.Captures == nil {
		writeError(w, http.StatusNotFound, "capture is disabled", "start the proxy with CHOKEPOINT_CAPTURE=true")
		return nil, false
	}
	return a.opts.Captures, true
}

func (a *API) listCaptures(w http.ResponseWriter, r *http.Request) {
	st, ok := a.captures(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	f, err := capture.ParseFilter(q.Get("q"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid filter", err.Error())
		return
	}
	limit := DefaultCaptureLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxCaptureLimit {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be an integer from 1 to %d", MaxCaptureLimit))
			return
		}
		limit = n
	}
	page := st.Page(f, limit, q.Get("before"), a.opts.ListBudget)
	resp := map[string]any{"captures": page.Summaries, "count": len(page.Summaries), "stored": st.Len(), "store": st.Stats()}
	if page.Next != "" {
		resp["next_before"] = page.Next
	}
	if page.Partial {
		// The time budget ran out: entries older than next_before were not
		// examined yet. Ask again with before=next_before.
		resp["partial"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) clearCaptures(w http.ResponseWriter, _ *http.Request) {
	st, ok := a.captures(w)
	if !ok {
		return
	}
	n := st.Clear()
	a.opts.Log.Info("captures cleared", "entries", n)
	writeJSON(w, http.StatusOK, map[string]int{"cleared": n})
}

func (a *API) getCapture(w http.ResponseWriter, r *http.Request) {
	st, ok := a.captures(w)
	if !ok {
		return
	}
	e, ok := st.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such capture", r.PathValue("id"))
		return
	}
	writeJSON(w, http.StatusOK, e)
}

func (a *API) diffCaptures(w http.ResponseWriter, r *http.Request) {
	st, ok := a.captures(w)
	if !ok {
		return
	}
	from, ok := st.Get(r.PathValue("a"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such capture", r.PathValue("a"))
		return
	}
	to, ok := st.Get(r.PathValue("b"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such capture", r.PathValue("b"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from.ID, "to": to.ID, "diff": diffResponses(from, to)})
}

// replayEdits are the optional changes of POST /captures/{id}/replay. Absent
// fields keep the captured value.
type replayEdits struct {
	Method  *string `json:"method"`
	Path    *string `json:"path"`
	Query   *string `json:"query"`
	Headers struct {
		Set    map[string]string `json:"set"`
		Remove []string          `json:"remove"`
	} `json:"headers"`
	// Body replaces the request body: a JSON string is sent as its text,
	// any other JSON value (object, array, number...) as its JSON encoding.
	Body json.RawMessage `json:"body"`
}

// replayCapture sends a captured request, optionally edited, through the
// proxy's own handler in-process: route match, limits, breaker and faults
// all apply, and the target is always an upstream of the routing table in
// force. The replay is captured as a new entry with replay_of set; the
// answer is its summary and the diff of its response against the original.
func (a *API) replayCapture(w http.ResponseWriter, r *http.Request) {
	st, ok := a.captures(w)
	if !ok {
		return
	}
	if a.opts.Replay == nil {
		writeError(w, http.StatusNotFound, "replay is not available")
		return
	}
	orig, ok := st.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such capture", r.PathValue("id"))
		return
	}
	var edits replayEdits
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.opts.MaxEditBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("replay edits larger than %d bytes", tooBig.Limit))
			return
		}
		writeError(w, http.StatusBadRequest, "read body", err.Error())
		return
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&edits); err != nil {
			writeError(w, http.StatusBadRequest, "replay edits do not decode", err.Error())
			return
		}
	}
	req, body, dropped, problems := buildReplay(r.Context(), orig, &edits)
	if len(problems) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "invalid replay edits", problems...)
		return
	}
	req.RemoteAddr = r.RemoteAddr

	select {
	case a.replays <- struct{}{}:
		defer func() { <-a.replays }()
	default:
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, fmt.Sprintf("at most %d replays may run at once", cap(a.replays)))
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), a.opts.ReplayTimeout)
	defer cancel()
	ctx, rp := proxy.WithReplay(ctx, orig.ID)
	req = req.WithContext(ctx)

	start := time.Now()
	rec := &replayWriter{header: http.Header{}, buf: capture.NewCapBuffer(a.opts.ReplayBodyLimit)}
	a.opts.Replay.ServeHTTP(rec, req)

	id := rp.ID
	if id == "" {
		// An earlier stage (route match, limiter, breaker) answered before
		// the capture stage: record the replay here so it is never lost.
		id = st.Add(capture.Entry{
			Time: start, Route: rp.Route, Method: req.Method, Host: req.Host,
			Path: req.URL.EscapedPath(), Query: req.URL.RawQuery,
			ReqHeader: req.Header, ReqBody: body,
			ReqSize: req.ContentLength, Status: rec.status(), RespHeader: rec.header,
			RespBody: rec.buf.Bytes(), RespTruncated: rec.buf.Truncated(), RespSize: rec.buf.Total(),
			Duration: time.Since(start), ReplayOf: orig.ID,
		})
	}
	replay, ok := st.Get(id)
	if !ok {
		writeError(w, http.StatusInternalServerError, "replay was not recorded")
		return
	}
	a.opts.Log.Info("capture replayed", "of", orig.ID, "id", id, "status", replay.Status)
	writeJSON(w, http.StatusOK, map[string]any{
		"entry":           replay.Summary(),
		"replay_of":       orig.ID,
		"dropped_headers": dropped.Headers,
		"dropped_query":   dropped.Query,
		"diff":            diffResponses(orig, replay),
	})
}

// buildReplay turns a captured entry plus edits into a request for the
// proxy handler. It returns the request, its body, the names of redacted
// headers that were left out (their real values were never stored) and
// every problem with the edits.
func buildReplay(ctx context.Context, e capture.Entry, ed *replayEdits) (*http.Request, []byte, replayDropped, []string) {
	var problems []string
	var dropped replayDropped
	if e.ReqHeaderTruncated {
		problems = append(problems,
			"the captured path, query or request headers were cut by the capture header budget, so the request cannot be replayed faithfully")
	}
	method := e.Method
	if ed.Method != nil {
		method = strings.ToUpper(strings.TrimSpace(*ed.Method))
		if !validMethod(method) {
			problems = append(problems, fmt.Sprintf("method %q is not a valid request method", *ed.Method))
		}
	}
	path := e.Path
	if ed.Path != nil {
		path = *ed.Path
	}
	query := e.Query
	if ed.Query != nil {
		query = strings.TrimPrefix(*ed.Query, "?")
	} else {
		query, dropped.Query = dropRedactedParams(query)
	}
	u, err := replayURL(path, query)
	if err != nil {
		problems = append(problems, err.Error())
	}

	header := e.ReqHeader.Clone()
	if header == nil {
		header = http.Header{}
	}
	for _, name := range replayStripped {
		header.Del(name)
	}
	for name, vs := range header {
		if slices.ContainsFunc(vs, capture.IsRedacted) {
			header.Del(name)
			dropped.Headers = append(dropped.Headers, name)
		}
	}
	for _, name := range ed.Headers.Remove {
		header.Del(name)
	}
	set := map[string]bool{}
	for name, v := range ed.Headers.Set {
		canon := http.CanonicalHeaderKey(name)
		switch {
		case !validHeaderName(name):
			problems = append(problems, fmt.Sprintf("header name %q is not valid", name))
		case set[canon]:
			problems = append(problems, fmt.Sprintf("header %s is set more than once (names are case-insensitive)", canon))
		case forbiddenEdit(name):
			problems = append(problems, fmt.Sprintf("header %s cannot be set on a replay", canon))
		case strings.ContainsAny(v, "\r\n\x00"):
			problems = append(problems, fmt.Sprintf("header %s: value contains a control character", canon))
		default:
			set[canon] = true
			header.Set(name, v)
			dropped.Headers = slices.DeleteFunc(dropped.Headers, func(d string) bool { return strings.EqualFold(d, name) })
		}
	}
	slices.Sort(dropped.Headers)

	// An absent body or "body": null keeps the captured body; "" sends none.
	body := e.ReqBody
	switch {
	case len(ed.Body) > 0 && !bytes.Equal(bytes.TrimSpace(ed.Body), []byte("null")):
		var s string
		if json.Unmarshal(ed.Body, &s) == nil {
			body = []byte(s)
		} else {
			body = ed.Body
		}
	case e.ReqTruncated:
		problems = append(problems, fmt.Sprintf(
			"the captured request body is incomplete (%d bytes kept of %d seen; cut at the body limit or not read to its end); supply the whole body in the body field",
			len(e.ReqBody), e.ReqSize))
	}
	if len(problems) > 0 {
		return nil, nil, dropped, problems
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, dropped, []string{err.Error()}
	}
	// Without GetBody, as for live traffic: a transport (the tracing one
	// does) may otherwise send a fresh copy of the body instead of reading
	// Body, and the capture tap would see an empty request body.
	req.GetBody = nil
	if len(body) == 0 {
		req.Body, req.ContentLength = http.NoBody, 0
	}
	req.Header = header
	req.Host = e.Host
	req.RequestURI = u.RequestURI()
	return req, body, dropped, nil
}

// replayDropped lists what a replay left out because its value was redacted.
type replayDropped struct {
	Headers []string
	Query   []string
}

// dropRedactedParams removes query parameters whose value is the redaction
// marker and returns the rest with the names removed.
func dropRedactedParams(q string) (string, []string) {
	if !strings.Contains(q, capture.RedactedValue) {
		return q, nil
	}
	var keep, names []string
	for _, part := range strings.Split(q, "&") {
		name, value, _ := strings.Cut(part, "=")
		if capture.IsRedacted(value) {
			names = append(names, name)
			continue
		}
		keep = append(keep, part)
	}
	return strings.Join(keep, "&"), names
}

// replayURL validates an edited path and query. The path must be an
// origin-form path ("/orders/1"): absolute URLs, scheme-relative "//host"
// forms, fragments and control characters are refused, so a replay can only
// name a path on this proxy.
func replayURL(path, query string) (*url.URL, error) {
	switch {
	case !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//"):
		return nil, fmt.Errorf("path %q must start with a single / (absolute URLs are not accepted)", path)
	case strings.ContainsAny(path, "?#") || hasCTL(path):
		return nil, fmt.Errorf("path %q must not contain ?, # or control characters (send the query separately)", path)
	case strings.Contains(query, "#") || hasCTL(query):
		return nil, fmt.Errorf("query %q must not contain # or control characters", query)
	}
	u, err := url.Parse(path)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return nil, fmt.Errorf("path %q is not a valid path", path)
	}
	u.RawQuery = query
	return u, nil
}

func hasCTL(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r == 0x7f })
}

func validMethod(m string) bool {
	if m == "" || len(m) > 32 || m == http.MethodConnect {
		return false
	}
	return validHeaderName(m)
}

// validHeaderName reports whether s is an RFC 9110 token.
func validHeaderName(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// replayWriter collects the proxy's answer to a replay; the body is kept up
// to a cap and counted beyond it.
type replayWriter struct {
	header http.Header
	code   int
	buf    *capture.CapBuffer
}

func (w *replayWriter) Header() http.Header { return w.header }

func (w *replayWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
}

func (w *replayWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.buf.Write(b)
}

// Flush lets streaming responses be replayed; there is nothing to flush.
func (w *replayWriter) Flush() {}

func (w *replayWriter) status() int {
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}

// responseDiff compares the responses of two entries.
type responseDiff struct {
	Equal   bool            `json:"equal"`
	Status  *valueChange    `json:"status,omitempty"`
	Headers []headerChange  `json:"headers,omitempty"`
	Body    jsondiff.Result `json:"body"`
	// BodyTruncated is set when either stored body was cut by the capture
	// body limit; the body diff then covers the stored part only.
	BodyTruncated bool `json:"body_truncated,omitempty"`
}

type valueChange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type headerChange struct {
	Name string   `json:"name"`
	From []string `json:"from,omitempty"`
	To   []string `json:"to,omitempty"`
}

func diffResponses(a, b capture.Entry) responseDiff {
	d := responseDiff{
		Body:          jsondiff.Compare(a.RespBody, b.RespBody, jsondiff.Options{}),
		BodyTruncated: a.RespTruncated || b.RespTruncated,
	}
	if a.Status != b.Status {
		d.Status = &valueChange{From: a.Status, To: b.Status}
	}
	names := map[string]bool{}
	for k := range a.RespHeader {
		names[http.CanonicalHeaderKey(k)] = true
	}
	for k := range b.RespHeader {
		names[http.CanonicalHeaderKey(k)] = true
	}
	for _, ig := range ignoredDiffHeaders {
		delete(names, ig)
	}
	sorted := make([]string, 0, len(names))
	for k := range names {
		sorted = append(sorted, k)
	}
	slices.Sort(sorted)
	for _, k := range sorted {
		from, to := a.RespHeader.Values(k), b.RespHeader.Values(k)
		if !slices.Equal(from, to) {
			d.Headers = append(d.Headers, headerChange{Name: k, From: from, To: to})
		}
	}
	d.Equal = d.Status == nil && len(d.Headers) == 0 && d.Body.Equal
	return d
}
