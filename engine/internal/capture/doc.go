// Package capture keeps recent proxied exchanges for inspection and replay.
//
// A Store is a bounded in-memory ring of Entry values. Add assigns each entry
// a time-ordered ID, redacts sensitive headers, caps both bodies and evicts
// the oldest entry once the ring is full. Get looks an entry up by ID, and
// List returns newest-first summaries that match a Filter, paged with a
// "before" cursor (the last ID of the previous page).
//
// # Secrets
//
// Capture is in memory by default: nothing reaches disk unless WithSQLite or
// another Persister is configured. Header values listed by WithRedact
// (DefaultRedactHeaders: Authorization, Proxy-Authorization, Cookie,
// Set-Cookie, X-Api-Key, Api-Key, X-Auth-Token, X-Csrf-Token,
// X-Amz-Security-Token and similar, matched case-insensitively) are replaced
// by RedactedValue in both request and response headers before an entry is
// stored or persisted, and so are the values of the query parameters listed
// by WithRedactQuery (DefaultRedactQuery: access_token, token, api_key, key,
// password, secret, signature and similar). Redaction does not cover request
// or response bodies or paths: tokens and personal data sent there are
// captured as they are, up to the body limit. Keep the capture store off for traffic like that, or keep
// the admin API that serves it private. IsRedacted tells a replay which
// header values are markers rather than real values. Clear empties the ring
// and, with a persister that implements Clearer, the database.
//
// # IDs and memory
//
// IDs are 16 lower-case hex digits of the Add time in Unix nanoseconds,
// bumped by one when two entries land on the same nanosecond, so they sort
// lexicographically in insertion order and are unique within a store. Bodies
// are copied and cut to the body limit (default 64 KiB each), and the path,
// query and headers of both directions share a header budget (default
// 16 KiB, see WithHeaderLimit), so the store holds at most about
// capacity x (2 x body limit + header budget) of entry data, about 144 MiB
// with the defaults, plus per-entry bookkeeping. ReqSize and RespSize keep
// the full sizes and ReqTruncated and RespTruncated say whether a body was
// cut; ReqHeaderTruncated and RespHeaderTruncated say whether the budget cut
// anything. CapBuffer helps
// callers tee a streamed body without buffering more than the limit.
//
// # Filter language
//
// ParseFilter accepts terms separated by spaces; all terms must match:
//
//	route:/orders     route label, exact; * matches any run of characters
//	path:/orders/*    request path, exact; * matches any run of characters
//	method:POST       request method, case-insensitive; method:GET,POST for any of several
//	host:api.local    request host, case-insensitive, * allowed
//	upstream:orders   upstream name, case-insensitive, * allowed
//	status:503        exact status; status:5xx for a class; status:>=400 (also >, <, <=)
//	latency:>300ms    duration comparison (>, >=, <, <=); a bare number is milliseconds
//	fault:delay       an injected fault of that kind (delay, status, drop); fault:any for any
//	timeout           free text: substring of the path, query or either body,
//	"order 42"        ignoring ASCII case; quote text with spaces or a colon
//	-status:2xx       a leading minus negates any term
//
// Inside quotes, \" and \\ escape a quote and a backslash. A filter is at
// most MaxFilterLen bytes and MaxFilterTerms terms. Errors are *SyntaxError
// values carrying the 1-based byte column of the problem. An empty filter
// matches every entry. Text search is linear in the size of the searched
// fields (Knuth-Morris-Pratt), and Store.Page bounds the time one listing
// may take; the store lock is never held while a filter runs.
//
// # JSON shape
//
// Entry and Summary implement json.Marshaler; Entry also implements
// json.Unmarshaler. Durations are float milliseconds. A body is a string when
// it is valid UTF-8 and otherwise standard base64 with a "*_encoding":
// "base64" field next to it. Empty fields marked optional below are omitted:
//
//	{
//	  "id": "18a2b3c4d5e6f708",
//	  "time": "2026-01-02T15:04:05.123456789Z",
//	  "route": "/orders",
//	  "method": "POST",
//	  "host": "api.local",
//	  "path": "/orders/42",
//	  "query": "debug=1",
//	  "upstream": "orders",
//	  "req_header": {"Authorization": ["[REDACTED]"], "Content-Type": ["application/json"]},
//	  "req_body": "{\"qty\":1}",
//	  "req_truncated": false,
//	  "req_size": 9,
//	  "status": 503,
//	  "resp_header": {"Content-Type": ["application/octet-stream"]},
//	  "resp_body": "AAEC",
//	  "resp_body_encoding": "base64",
//	  "resp_truncated": false,
//	  "resp_size": 3,
//	  "duration_ms": 12.5,
//	  "replay_of": "18a2b3c4d5e6f700",
//	  "error": "upstream timeout",
//	  "attempts": 2,
//	  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
//	  "fault": "delay"
//	}
//
// query, upstream, the encodings, replay_of, error, attempts, trace_id and
// fault are optional; attempts appears on routes with retry or hedge rules,
// trace_id when tracing is on, fault (the kinds injected, comma-separated)
// when a fault fired. A Summary
// leaves out headers and bodies:
//
//	{"id": "18a2b3c4d5e6f708", "time": "2026-01-02T15:04:05.123456789Z", "route": "/orders",
//	 "method": "POST", "host": "api.local", "path": "/orders/42", "query": "debug=1",
//	 "status": 503, "duration_ms": 12.5, "req_size": 9, "resp_size": 3,
//	 "req_truncated": false, "resp_truncated": false}
//
// In a Summary, query, replay_of, error, trace_id, upstream and fault are
// optional as well.
//
// # Persistence
//
// WithSQLite, or OpenSQLite passed to WithPersister, adds a SQLite database
// (pure Go driver, WAL mode, schema migrated on open, file mode 0600). The
// store loads the newest entries from it on start, re-applying the current
// limits and redaction lists, so captures survive a restart. Every new entry
// goes to a bounded queue that keeps the newest entries; a background
// goroutine writes the queue in batches once per flush interval (one second
// by default), so under load the database gets at most about queue-size rows
// per interval and older queued entries are skipped (Stats().Skipped). With
// WithSQLite the queue holds max(1024, capacity) entries, so the skipped ones
// are always entries the ring has evicted too. Add never blocks on disk. A batch that fails to write is counted
// in Stats().WriteErrors and logged (see WithLogger). The database keeps the
// newest rows up to WithMaxRows, or the store capacity when that is not set.
// Close writes what is queued and closes the database; a crash loses at most
// the last flush interval.
package capture
