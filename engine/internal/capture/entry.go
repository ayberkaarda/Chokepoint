package capture

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"time"
	"unicode/utf8"
)

// Entry is one captured exchange. Route is the route label (its path
// prefix), Upstream the upstream name, and Query the raw query string
// without the "?". Status is the status the client got; Error says why
// forwarding failed, when it did (Status 0 means no status was recorded at
// all). ReplayOf holds the ID of the entry this one replays.
//
// ReqTruncated means the stored request body is not the whole body: it was
// cut at the body limit, or the upstream answered before the body was read
// to its end. ReqHeaderTruncated means the path, the query or a request
// header was cut by the header budget; RespHeaderTruncated the same for the
// response headers.
//
// Attempts is the number of upstream attempts sent for the exchange on a
// route with retry or hedge rules (retries and hedged copies included); 0
// on other routes, where there is always one. The entry records the response
// the client got, not the discarded attempts.
//
// TraceID is the W3C trace ID of the request's server span (32 lowercase
// hex digits) when tracing is on, so an entry can be opened in the trace
// backend; empty otherwise.
type Entry struct {
	ID       string
	Time     time.Time
	Route    string
	Method   string
	Host     string
	Path     string
	Query    string
	Upstream string

	ReqHeader    http.Header
	ReqBody      []byte
	ReqTruncated bool
	ReqSize      int64
	// ReqHeaderTruncated: the path, query or request headers were cut.
	ReqHeaderTruncated bool

	Status        int
	RespHeader    http.Header
	RespBody      []byte
	RespTruncated bool
	RespSize      int64
	// RespHeaderTruncated: response headers were left out.
	RespHeaderTruncated bool

	Duration time.Duration
	ReplayOf string
	Error    string
	Attempts int
	TraceID  string
	// Fault lists the kinds of the faults injected into the exchange
	// (delay, status, drop), comma-separated in rule order; empty when none.
	Fault string
}

// Summary is an Entry without headers and bodies, as List returns it.
type Summary struct {
	ID            string
	Time          time.Time
	Route         string
	Method        string
	Host          string
	Path          string
	Query         string
	Status        int
	Duration      time.Duration
	ReqSize       int64
	RespSize      int64
	ReqTruncated  bool
	RespTruncated bool
	// ReqHeaderTruncated or RespHeaderTruncated is set (see Entry).
	HeadersTruncated bool
	ReplayOf         string
	Error            string
	TraceID          string
	Upstream         string
	Fault            string
}

// Summary returns e without headers and bodies.
func (e *Entry) Summary() Summary {
	return Summary{
		ID: e.ID, Time: e.Time, Route: e.Route, Method: e.Method, Host: e.Host,
		Path: e.Path, Query: e.Query, Status: e.Status, Duration: e.Duration,
		ReqSize: e.ReqSize, RespSize: e.RespSize,
		ReqTruncated: e.ReqTruncated, RespTruncated: e.RespTruncated,
		HeadersTruncated: e.ReqHeaderTruncated || e.RespHeaderTruncated,
		ReplayOf:         e.ReplayOf, Error: e.Error, TraceID: e.TraceID,
		Upstream: e.Upstream, Fault: e.Fault,
	}
}

// Clone returns a deep copy of e: headers and bodies are not shared.
func (e *Entry) Clone() Entry {
	c := *e
	c.ReqHeader = e.ReqHeader.Clone()
	c.RespHeader = e.RespHeader.Clone()
	c.ReqBody = cloneBytes(e.ReqBody)
	c.RespBody = cloneBytes(e.RespBody)
	return c
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append(make([]byte, 0, len(b)), b...)
}

const encodingBase64 = "base64"

type entryJSON struct {
	ID               string      `json:"id"`
	Time             time.Time   `json:"time"`
	Route            string      `json:"route"`
	Method           string      `json:"method"`
	Host             string      `json:"host"`
	Path             string      `json:"path"`
	Query            string      `json:"query,omitempty"`
	Upstream         string      `json:"upstream,omitempty"`
	ReqHeader        http.Header `json:"req_header"`
	ReqBody          string      `json:"req_body"`
	ReqBodyEncoding  string      `json:"req_body_encoding,omitempty"`
	ReqTruncated     bool        `json:"req_truncated"`
	ReqSize          int64       `json:"req_size"`
	ReqHeaderCut     bool        `json:"req_header_truncated,omitempty"`
	Status           int         `json:"status"`
	RespHeader       http.Header `json:"resp_header"`
	RespBody         string      `json:"resp_body"`
	RespBodyEncoding string      `json:"resp_body_encoding,omitempty"`
	RespTruncated    bool        `json:"resp_truncated"`
	RespSize         int64       `json:"resp_size"`
	RespHeaderCut    bool        `json:"resp_header_truncated,omitempty"`
	DurationMS       float64     `json:"duration_ms"`
	ReplayOf         string      `json:"replay_of,omitempty"`
	Error            string      `json:"error,omitempty"`
	Attempts         int         `json:"attempts,omitempty"`
	TraceID          string      `json:"trace_id,omitempty"`
	Fault            string      `json:"fault,omitempty"`
}

type summaryJSON struct {
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	Route         string    `json:"route"`
	Method        string    `json:"method"`
	Host          string    `json:"host"`
	Path          string    `json:"path"`
	Query         string    `json:"query,omitempty"`
	Status        int       `json:"status"`
	DurationMS    float64   `json:"duration_ms"`
	ReqSize       int64     `json:"req_size"`
	RespSize      int64     `json:"resp_size"`
	ReqTruncated  bool      `json:"req_truncated"`
	RespTruncated bool      `json:"resp_truncated"`
	HeadersCut    bool      `json:"headers_truncated,omitempty"`
	ReplayOf      string    `json:"replay_of,omitempty"`
	Error         string    `json:"error,omitempty"`
	TraceID       string    `json:"trace_id,omitempty"`
	Upstream      string    `json:"upstream,omitempty"`
	Fault         string    `json:"fault,omitempty"`
}

// encodeBody returns b as text when it is valid UTF-8 and as base64 with
// the encoding name otherwise.
func encodeBody(b []byte) (body, encoding string) {
	if utf8.Valid(b) {
		return string(b), ""
	}
	return base64.StdEncoding.EncodeToString(b), encodingBase64
}

func decodeBody(body, encoding, field string) ([]byte, error) {
	switch encoding {
	case "":
		if body == "" {
			return nil, nil
		}
		return []byte(body), nil
	case encodingBase64:
		b, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, fmt.Errorf("capture: %s: %w", field, err)
		}
		return b, nil
	default:
		return nil, fmt.Errorf("capture: %s_encoding: unknown encoding %q", field, encoding)
	}
}

func durationMS(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func fromMS(ms float64) time.Duration {
	return time.Duration(math.Round(ms * float64(time.Millisecond)))
}

// MarshalJSON implements json.Marshaler with the shape documented in the
// package comment.
func (e Entry) MarshalJSON() ([]byte, error) {
	j := entryJSON{
		ID: e.ID, Time: e.Time, Route: e.Route, Method: e.Method, Host: e.Host,
		Path: e.Path, Query: e.Query, Upstream: e.Upstream,
		ReqHeader: e.ReqHeader, ReqTruncated: e.ReqTruncated, ReqSize: e.ReqSize,
		Status: e.Status, RespHeader: e.RespHeader, RespTruncated: e.RespTruncated,
		RespSize: e.RespSize, DurationMS: durationMS(e.Duration),
		ReplayOf: e.ReplayOf, Error: e.Error, Attempts: e.Attempts, TraceID: e.TraceID, Fault: e.Fault,
		ReqHeaderCut: e.ReqHeaderTruncated, RespHeaderCut: e.RespHeaderTruncated,
	}
	if j.ReqHeader == nil {
		j.ReqHeader = http.Header{}
	}
	if j.RespHeader == nil {
		j.RespHeader = http.Header{}
	}
	j.ReqBody, j.ReqBodyEncoding = encodeBody(e.ReqBody)
	j.RespBody, j.RespBodyEncoding = encodeBody(e.RespBody)
	return json.Marshal(j)
}

// UnmarshalJSON implements json.Unmarshaler for the shape MarshalJSON
// writes.
func (e *Entry) UnmarshalJSON(data []byte) error {
	var j entryJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	reqBody, err := decodeBody(j.ReqBody, j.ReqBodyEncoding, "req_body")
	if err != nil {
		return err
	}
	respBody, err := decodeBody(j.RespBody, j.RespBodyEncoding, "resp_body")
	if err != nil {
		return err
	}
	*e = Entry{
		ID: j.ID, Time: j.Time, Route: j.Route, Method: j.Method, Host: j.Host,
		Path: j.Path, Query: j.Query, Upstream: j.Upstream,
		ReqHeader: j.ReqHeader, ReqBody: reqBody, ReqTruncated: j.ReqTruncated, ReqSize: j.ReqSize,
		Status: j.Status, RespHeader: j.RespHeader, RespBody: respBody,
		RespTruncated: j.RespTruncated, RespSize: j.RespSize,
		Duration: fromMS(j.DurationMS), ReplayOf: j.ReplayOf, Error: j.Error, Attempts: j.Attempts,
		TraceID: j.TraceID, Fault: j.Fault,
		ReqHeaderTruncated: j.ReqHeaderCut, RespHeaderTruncated: j.RespHeaderCut,
	}
	return nil
}

// MarshalJSON implements json.Marshaler with the shape documented in the
// package comment.
func (s Summary) MarshalJSON() ([]byte, error) {
	return json.Marshal(summaryJSON{
		ID: s.ID, Time: s.Time, Route: s.Route, Method: s.Method, Host: s.Host,
		Path: s.Path, Query: s.Query, Status: s.Status, DurationMS: durationMS(s.Duration),
		ReqSize: s.ReqSize, RespSize: s.RespSize,
		ReqTruncated: s.ReqTruncated, RespTruncated: s.RespTruncated,
		HeadersCut: s.HeadersTruncated, ReplayOf: s.ReplayOf, Error: s.Error, TraceID: s.TraceID,
		Upstream: s.Upstream, Fault: s.Fault,
	})
}
