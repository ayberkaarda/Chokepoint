package admin

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
)

// NoteHeader carries an optional free-text note stored with a new version.
const NoteHeader = "X-Chokepoint-Note"

// versionDoc is the JSON shape of a version: its metadata and, unless it is
// a list entry, its rules. Rules are rendered through YAML so that durations
// read "250ms" rather than integer nanoseconds; the document can be sent back
// to PUT /rules unchanged.
type versionDoc struct {
	Version int       `json:"version"`
	Created time.Time `json:"created_at"`
	Source  string    `json:"source"`
	Note    string    `json:"note,omitempty"`
	Routes  int       `json:"routes"`
	Current bool      `json:"current"`
	Rules   any       `json:"rules,omitempty"`
}

func (a *API) doc(v *rules.Version, withRules bool) (versionDoc, error) {
	d := versionDoc{
		Version: v.Number, Created: v.Created, Source: v.Source, Note: v.Note,
		Routes: len(v.Rules.Routes), Current: v.Number == a.store.Current().Number,
	}
	if withRules {
		raw, err := yaml.Marshal(redacted(v.Rules))
		if err != nil {
			return d, err
		}
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return d, err
		}
		d.Rules = m
	}
	return d, nil
}

func etag(n int) string { return `"` + strconv.Itoa(n) + `"` }

// writeVersion answers with v (rules included) as JSON, or with its rules
// alone as YAML when the request asks for ?format=yaml.
func (a *API) writeVersion(w http.ResponseWriter, r *http.Request, v *rules.Version) {
	w.Header().Set("ETag", etag(v.Number))
	if r.URL.Query().Get("format") == "yaml" {
		raw, err := yaml.Marshal(redacted(v.Rules))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "encode rules", err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/yaml")
		// Served as application/yaml with nosniff (see ServeHTTP), never as HTML.
		_, _ = w.Write(raw) //nolint:gosec // G705: not rendered by a browser
		return
	}
	d, err := a.doc(v, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "encode rules", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// rulesSchema serves the JSON Schema (draft 2020-12) of a rule set, for
// editors such as the dashboard's.
func (a *API) rulesSchema(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/schema+json")
	_, _ = w.Write(config.Schema())
}

func (a *API) getRules(w http.ResponseWriter, r *http.Request) {
	v := a.store.Current()
	if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag(v.Number) {
		w.Header().Set("ETag", etag(v.Number))
		w.WriteHeader(http.StatusNotModified)
		return
	}
	a.writeVersion(w, r, v)
}

// putRules replaces the rule set. The request must name the version it was
// based on: If-Match: "<n>" or a top-level base_version field in the body.
func (a *API) putRules(w http.ResponseWriter, r *http.Request) {
	body, ok := a.readBody(w, r)
	if !ok {
		return
	}
	cfg, fromBody, ok := a.parseRules(w, body)
	if !ok {
		return
	}
	if cfg.Routes == nil {
		writeError(w, http.StatusBadRequest,
			"the document has no routes field; send routes: [] to remove every route on purpose")
		return
	}
	base, err := ifMatch(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if base == nil {
		base = fromBody
	}
	if base == nil {
		writeError(w, http.StatusPreconditionRequired,
			`name the version these rules are based on: If-Match: "<version>" or a base_version field`)
		return
	}
	// Credentials the API served redacted come back as the placeholder: put
	// the real ones of the base version back. A stale base fails in Apply.
	if prev, err := a.store.Get(*base); err == nil {
		if err := restoreCredentials(cfg, prev.Rules); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	note, err := noteFrom(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	v, err := a.store.Apply(cfg, *base, rules.SourceAPI, note)
	if !a.writeStoreError(w, err) {
		return
	}
	a.opts.Log.Info("rules applied", "version", v.Number, "routes", len(v.Rules.Routes), "source", v.Source)
	a.writeVersion(w, r, v)
}

// validateRules is a dry run: it decodes and validates the body without
// applying it.
func (a *API) validateRules(w http.ResponseWriter, r *http.Request) {
	body, ok := a.readBody(w, r)
	if !ok {
		return
	}
	cfg, _, ok := a.parseRules(w, body)
	if !ok {
		return
	}
	if err := restoreCredentials(cfg, a.store.Current().Rules); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid": true, "routes": len(cfg.Routes), "upstreams": len(cfg.Upstreams),
	})
}

func (a *API) listVersions(w http.ResponseWriter, _ *http.Request) {
	vs := a.store.Versions()
	out := make([]versionDoc, 0, len(vs))
	for _, v := range vs {
		d, _ := a.doc(v, false) // without rules it cannot fail
		out = append(out, d)
	}
	writeJSON(w, http.StatusOK, map[string]any{"current": a.store.Current().Number, "versions": out})
}

func (a *API) getVersion(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "version must be an integer")
		return
	}
	v, err := a.store.Get(n)
	if !a.writeStoreError(w, err) {
		return
	}
	a.writeVersion(w, r, v)
}

// rollback applies a kept version's rules again as a new version. The base
// version must come in If-Match: a header a cross-site form cannot send.
func (a *API) rollback(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "version must be an integer")
		return
	}
	base, err := ifMatch(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if base == nil {
		writeError(w, http.StatusPreconditionRequired, `name the current version: If-Match: "<version>"`)
		return
	}
	note, err := noteFrom(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	v, err := a.store.Rollback(n, *base, note)
	if !a.writeStoreError(w, err) {
		return
	}
	a.opts.Log.Info("rules rolled back", "version", v.Number, "to", n)
	a.writeVersion(w, r, v)
}

// writeStoreError answers for a store error and reports whether there was none.
func (a *API) writeStoreError(w http.ResponseWriter, err error) bool {
	var conflict *rules.ConflictError
	var invalid *rules.InvalidError
	switch {
	case err == nil:
		return true
	case errors.As(err, &conflict):
		w.Header().Set("ETag", etag(conflict.Current))
		writeError(w, http.StatusConflict, "rules changed since the base version; fetch the current rules and retry",
			fmt.Sprintf("base version %d, current version %d", conflict.Base, conflict.Current))
	case errors.Is(err, rules.ErrNotFound):
		writeError(w, http.StatusNotFound, "version not found (only the most recent versions are kept)")
	case errors.As(err, &invalid):
		writeError(w, http.StatusUnprocessableEntity, "invalid rules", invalid.Problems...)
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
	return false
}

func (a *API) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.opts.MaxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("rules document larger than %d bytes", tooBig.Limit))
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "read body", err.Error())
		return nil, false
	}
	return body, true
}

// parseRules decodes and validates a rules document, answering 400 when it
// does not decode and 422 with every problem when it does not validate. It
// also returns the document's base_version field, if any.
func (a *API) parseRules(w http.ResponseWriter, body []byte) (*config.Config, *int, bool) {
	// One document at a time: parallel requests cannot stack up decode memory.
	a.parseMu.Lock()
	cfg, base, err := rules.ParseDocument(body)
	a.parseMu.Unlock()
	var invalid *rules.InvalidError
	switch {
	case err == nil:
		return cfg, base, true
	case errors.As(err, &invalid) && invalid.Decode:
		writeInvalid(w, http.StatusBadRequest, "rules document does not decode as YAML or JSON", invalid)
	case errors.As(err, &invalid):
		writeInvalid(w, http.StatusUnprocessableEntity, "invalid rules", invalid)
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
	return nil, nil, false
}

// writeInvalid answers an invalid rules document: every problem in details,
// and those that concern a known field again in problems with its path.
func writeInvalid(w http.ResponseWriter, code int, msg string, invalid *rules.InvalidError) {
	body := errorBody{Error: msg, Details: invalid.Problems}
	for _, p := range invalid.Located {
		body.Problems = append(body.Problems, fieldProblem{Path: p.Path, Message: p.Message})
	}
	writeJSON(w, code, body)
}

// noteFrom reads the X-Chokepoint-Note header. A value that starts with
// the RFC 8187 prefix (UTF-8 and two apostrophes, any case) is the extended form: the rest is
// percent-decoded and must be valid UTF-8, so a note in any language fits in
// a header. Any other value is taken as it is. The store caps the decoded
// note at rules.MaxNoteLen bytes.
func noteFrom(r *http.Request) (string, error) {
	raw := r.Header.Get(NoteHeader)
	note := raw
	const prefix = "utf-8'"
	if len(raw) >= len(prefix) && strings.EqualFold(raw[:len(prefix)], prefix) {
		// UTF-8'<language>'<percent-encoded text>; the language tag is
		// optional and ignored.
		lang, enc, ok := strings.Cut(raw[len(prefix):], "'")
		if !ok || len(lang) > 35 {
			return "", fmt.Errorf("%s: want UTF-8'<language>'<percent-encoded text>", NoteHeader)
		}
		var err error
		if note, err = url.PathUnescape(enc); err != nil {
			return "", fmt.Errorf("%s: invalid percent-encoding", NoteHeader)
		}
		if !utf8.ValidString(note) {
			return "", fmt.Errorf("%s: the decoded note is not valid UTF-8", NoteHeader)
		}
	}
	for _, c := range note {
		// Control characters (line breaks, escapes) and bidirectional
		// overrides would let a note forge or reorder what the version list
		// shows.
		if (unicode.IsControl(c) && c != '\t') || (c >= 0x202A && c <= 0x202E) || (c >= 0x2066 && c <= 0x2069) {
			return "", fmt.Errorf("%s: control and bidirectional formatting characters are not allowed (U+%04X)", NoteHeader, c)
		}
	}
	return note, nil
}

// ifMatch parses If-Match: "<n>", the strong entity tag of GET /rules (a
// bare number is accepted too). Weak tags (W/"<n>"), "*", lists and
// malformed quoting are refused: a write must name exactly one version.
func ifMatch(r *http.Request) (*int, error) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		return nil, nil
	}
	s := raw
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || strings.ContainsAny(s, `"+- `) {
		return nil, fmt.Errorf("If-Match must name one version as a strong entity tag, such as %s", etag(1))
	}
	return &n, nil
}

// redacted returns a copy of cfg whose upstream URLs carry no credentials:
// any userinfo (user name and password) is replaced by "xxxxx", so
// credentials embedded in upstream URLs never leave the proxy. A document
// read from the API and sent back must have them filled in again.
func redacted(cfg *config.Config) *config.Config {
	c := *cfg
	if cfg.Upstreams != nil {
		c.Upstreams = make(map[string]config.Upstream, len(cfg.Upstreams))
		for name, up := range cfg.Upstreams {
			out := config.Upstream{URL: redactURL(up.URL)}
			if up.Endpoints != nil {
				out.Endpoints = make([]string, len(up.Endpoints))
				for i, e := range up.Endpoints {
					out.Endpoints[i] = redactURL(e)
				}
			}
			c.Upstreams[name] = out
		}
	}
	c.Routes = make([]config.Route, len(cfg.Routes))
	for i, rt := range cfg.Routes {
		rt.Upstream = redactURL(rt.Upstream)
		c.Routes[i] = rt
	}
	return &c
}

func redactURL(raw string) string {
	if !strings.Contains(raw, "@") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.User(redactedUser)
	return u.String()
}

// redactedUser replaces the user information of upstream URLs in output.
const redactedUser = "xxxxx"

// hasPlaceholder reports whether raw is a URL whose user information is the
// redaction placeholder.
func hasPlaceholder(raw string) bool {
	if !strings.Contains(raw, redactedUser+"@") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return false
	}
	_, hasPass := u.User.Password()
	return u.User.Username() == redactedUser && !hasPass
}

// restoreCredentials replaces URLs that carry the redaction placeholder with
// the real URLs of prev: an upstream's URL or endpoint with the same
// redacted form in the upstream of the same name, a route's literal upstream
// URL with the same redacted form in any route. A placeholder with nothing
// (or more than one candidate) to restore is an error, so the placeholder is
// never applied as a credential.
func restoreCredentials(cfg, prev *config.Config) error {
	lookup := func(candidates []string, raw string) (string, error) {
		found := ""
		for _, c := range candidates {
			if redactURL(c) == raw && c != raw {
				if found != "" && found != c {
					return "", fmt.Errorf("upstream URL %s: the redacted credentials match more than one stored URL; send the real credentials", raw)
				}
				found = c
			}
		}
		if found == "" {
			return "", fmt.Errorf("upstream URL %s: carries the redacted placeholder %q but no stored URL matches it; send the real credentials", raw, redactedUser+"@")
		}
		return found, nil
	}
	for name, up := range cfg.Upstreams {
		stored := prev.Upstreams[name].All()
		changed := false
		if hasPlaceholder(up.URL) {
			real, err := lookup(stored, up.URL)
			if err != nil {
				return fmt.Errorf("upstreams.%s: %w", name, err)
			}
			up.URL, changed = real, true
		}
		for i, e := range up.Endpoints {
			if hasPlaceholder(e) {
				real, err := lookup(stored, e)
				if err != nil {
					return fmt.Errorf("upstreams.%s: %w", name, err)
				}
				up.Endpoints[i], changed = real, true // cfg is a fresh decode: ours to change
			}
		}
		if changed {
			cfg.Upstreams[name] = up
		}
	}
	var literals []string
	for _, rt := range prev.Routes {
		literals = append(literals, rt.Upstream)
	}
	for i := range cfg.Routes {
		if hasPlaceholder(cfg.Routes[i].Upstream) {
			real, err := lookup(literals, cfg.Routes[i].Upstream)
			if err != nil {
				return fmt.Errorf("routes[%d]: %w", i, err)
			}
			cfg.Routes[i].Upstream = real
		}
	}
	return nil
}
