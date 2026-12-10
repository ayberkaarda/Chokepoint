package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// SchemaID is the $id of the rule set's JSON Schema.
const SchemaID = "https://github.com/ayberkaarda/chokepoint/rules.schema.json"

// durationPattern matches a Go duration string such as "250ms" or "1m30s"
// (time.ParseDuration, which also accepts a leading plus sign); negative
// durations are never valid in rules.
const durationPattern = `^\+?(0|(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$`

// urlPattern matches what validateURL accepts: an http or https scheme in
// any case (url.Parse lowers it) and a host without user information.
const urlPattern = `^[hH][tT][tT][pP]([sS])?://[^/?#@]+([/?#].*)?$`

// hedgeAfterPattern matches a hedge delay: a percentile p50 to p99.9 or a
// duration (see ParseHedgeAfter, which also bounds both).
const hedgeAfterPattern = `^([pP]((5[0-9]|[6-8][0-9]|9[0-8])(\.[0-9]*)?|99(\.([0-8][0-9]*|90*)?)?)|\+?(([0-9]+(\.[0-9]*)?|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$`

// schemaField documents one field of the rule model: its description and the
// JSON Schema keywords that constrain it beyond its Go type. Keys of
// fieldDocs are "Type.yaml_name"; TestSchemaCoversRuleModel fails when a
// field of the model has no entry or an entry names no field, so the schema
// cannot drift from the structs.
type schemaField struct {
	desc string
	kw   map[string]any
}

var fieldDocs = map[string]schemaField{
	"Config.version":   {"Rule set version. The admin API assigns the next number on every change; a file may start anywhere.", map[string]any{"minimum": 0}},
	"Config.upstreams": {"Named upstreams that routes refer to by name.", map[string]any{"maxProperties": MaxUpstreams}},
	"Config.routes":    {"Routes, matched by the longest path prefix at a segment boundary.", map[string]any{"maxItems": MaxRoutes}},

	"Upstream.url":       {"Base URL of a single endpoint (http or https).", map[string]any{"pattern": urlPattern}},
	"Upstream.endpoints": {"Base URLs of several endpoints, used in round-robin order.", map[string]any{"maxItems": MaxEndpoints, "items": map[string]any{"type": "string", "pattern": urlPattern}}},

	"Route.match":        {"Which requests the route applies to.", nil},
	"Route.upstream":     {"Name of an entry in upstreams, or an absolute http(s) URL.", map[string]any{"minLength": 1}},
	"Route.rate_limit":   {"Admission control: 429 with Retry-After once the limit is spent.", nil},
	"Route.breaker":      {"Circuit breaker: 503 with Retry-After while open; the upstream is not contacted.", nil},
	"Route.faults":       {"Faults injected after the breaker, each drawn independently per request in order.", map[string]any{"maxItems": MaxFaults}},
	"Route.retry":        {"Retries of failed attempts, capped by a budget.", nil},
	"Route.hedge":        {"Hedged copies of slow safe requests (GET, HEAD, OPTIONS without a body).", nil},
	"Route.timeout":      {"Upstream inactivity limit before the response headers (restarted by request body progress). Empty uses the proxy default.", nil},
	"Route.body_timeout": {"Idle limit between two reads of the client's request body. Empty uses the proxy default.", nil},

	"Match.path_prefix": {"Path prefix, matched at segment boundaries: /orders matches /orders and /orders/7, not /ordersX.", map[string]any{"pattern": "^/"}},
	"Match.method":      {"Methods the route accepts; empty accepts all.", map[string]any{"maxItems": MaxMethods, "items": map[string]any{"enum": sortedMethods()}}},

	"RateLimit.algo":   {"token_bucket (per replica) or sliding_window (shared by all replicas through Redis).", map[string]any{"enum": []string{AlgoTokenBucket, AlgoSlidingWindow}}},
	"RateLimit.limit":  {"Requests admitted per window.", map[string]any{"minimum": 1}},
	"RateLimit.window": {"Window length, such as 1s or 10s.", nil},
	"RateLimit.key":    {"Bucket key: empty (one bucket for the route), ip (client address, IPv6 per /64) or header:<Name>.", map[string]any{"pattern": "^(|ip|header:.+)$"}},

	"Breaker.error_rate":   {"Share of failed requests (5xx caused by the upstream) that opens the breaker.", map[string]any{"exclusiveMinimum": 0, "maximum": 1}},
	"Breaker.min_requests": {"Requests in the rolling window before the error rate is judged.", map[string]any{"minimum": 1}},
	"Breaker.open_for":     {"How long the breaker stays open before half-open probes.", nil},

	"Fault.type":        {"delay (hold, then forward), status (answer without the upstream) or drop (close the connection).", map[string]any{"enum": []string{FaultDelay, FaultStatus, FaultDrop}}},
	"Fault.ms":          {"Delay in milliseconds (delay faults).", map[string]any{"minimum": 1, "maximum": MaxFaultDelayMs}},
	"Fault.jitter_ms":   {"Delay spread: uniformly within ms ± jitter_ms (delay faults).", map[string]any{"minimum": 0, "maximum": MaxFaultDelayMs}},
	"Fault.code":        {"Status to answer with (status faults).", map[string]any{"minimum": 200, "maximum": 599}},
	"Fault.body":        {"Body of the injected answer (status faults).", map[string]any{"maxLength": MaxFaultBody}},
	"Fault.probability": {"Chance in [0, 1] that the fault applies to a request.", map[string]any{"minimum": 0, "maximum": 1}},

	"Retry.attempts":       {"Most attempts per request, the first included.", map[string]any{"minimum": 2, "maximum": MaxRetryAttempts}},
	"Retry.budget_ratio":   {"Retries allowed per successful request over a rolling 10 s window.", map[string]any{"exclusiveMinimum": 0, "maximum": 1}},
	"Retry.min_per_second": {"Retry reserve per second of the window, on top of the ratio.", map[string]any{"minimum": 0, "maximum": MaxRetryMinPerSecond}},
	"Retry.on":             {"Retryable conditions: connect_error or a 5xx status. Empty means connect_error, 502, 503, 504.", map[string]any{"maxItems": 16, "items": map[string]any{"pattern": "^(" + RetryConnectError + "|5[0-9][0-9])$"}}},
	"Retry.backoff":        {"Base of the exponential back-off between attempts (default 25ms, at most 5s).", nil},

	"Hedge.after":        {"Hedge delay: a percentile p50 to p99.9 of the route's upstream time to headers, or a fixed duration up to 60s.", map[string]any{"pattern": hedgeAfterPattern}},
	"Hedge.max_extra":    {"Extra copies per request (default 1).", map[string]any{"minimum": 0, "maximum": MaxHedgeExtra}},
	"Hedge.budget_ratio": {"Hedges allowed per request over a rolling 10 s window (default 0.05).", map[string]any{"minimum": 0, "maximum": 1}},
	"Hedge.min_delay":    {"Floor of a percentile delay (default 5ms).", nil},
	"Hedge.max_delay":    {"Ceiling of a percentile delay, also used until enough samples exist (default 1s).", nil},
}

// typeDocs describe the object types and list their required fields (what
// Validate requires, not what YAML may omit).
var typeDocs = map[string]struct {
	desc     string
	required []string
}{
	"Config":    {"A versioned Chokepoint rule set.", nil},
	"Upstream":  {"A forwarding target: an object with url or endpoints, a URL string or a list of URLs.", nil},
	"Route":     {"A request matcher bound to an upstream and the policies applied on the way.", []string{"match", "upstream"}},
	"Match":     {"Selects requests by path prefix and, optionally, method.", []string{"path_prefix"}},
	"RateLimit": {"Rate limit of a route.", []string{"algo", "limit", "window"}},
	"Breaker":   {"Circuit breaker of a route.", []string{"error_rate", "min_requests", "open_for"}},
	"Fault":     {"An injected failure applied with a probability.", []string{"type"}},
	"Retry":     {"Retry rule of a route.", []string{"attempts", "budget_ratio"}},
	"Hedge":     {"Hedge rule of a route.", []string{"after"}},
}

func sortedMethods() []string {
	out := make([]string, 0, len(validMethods))
	for m := range validMethods {
		out = append(out, m)
	}
	slices.Sort(out)
	return out
}

var (
	schemaOnce sync.Once
	schemaJSON []byte
)

// Schema returns the JSON Schema (draft 2020-12) of a rule set, generated
// from the Config structs and the limits of this package. Documents that
// pass Validate pass the schema; the schema cannot express the checks that
// span fields (upstream names resolve, no two routes share a prefix and
// methods, jitter_ms at most ms) or bound values inside a string (a fixed
// hedge delay of at most 60s, ms plus jitter_ms), which Validate and POST
// /rules/validate still make. TestSchemaAgreesWithValidateOnEdges holds
// both sides to the same answer on the edge cases of each pattern.
func Schema() []byte {
	schemaOnce.Do(func() {
		b, err := json.MarshalIndent(buildSchema(), "", "  ")
		if err != nil {
			panic(err) // the schema is built from static data
		}
		b = append(b, '\n')
		schemaJSON = b
	})
	return schemaJSON
}

var durationType = reflect.TypeOf(time.Duration(0))

func buildSchema() map[string]any {
	defs := map[string]any{
		"duration": map[string]any{
			"type":        "string",
			"description": "A duration such as 250ms, 1s or 1m30s.",
			"pattern":     durationPattern,
		},
	}
	for _, t := range []reflect.Type{
		reflect.TypeOf(Route{}), reflect.TypeOf(Match{}), reflect.TypeOf(RateLimit{}),
		reflect.TypeOf(Breaker{}), reflect.TypeOf(Fault{}), reflect.TypeOf(Retry{}), reflect.TypeOf(Hedge{}),
	} {
		defs[t.Name()] = objectSchema(t)
	}
	up := objectSchema(reflect.TypeOf(Upstream{}))
	upURL := map[string]any{"type": "string", "pattern": urlPattern}
	defs["Upstream"] = map[string]any{
		"description": typeDocs["Upstream"].desc,
		"oneOf": []any{
			upURL,
			map[string]any{"type": "array", "minItems": 1, "maxItems": MaxEndpoints, "items": upURL},
			map[string]any{
				"type": "object", "properties": up["properties"], "additionalProperties": false,
				"anyOf": []any{map[string]any{"required": []string{"url"}}, map[string]any{"required": []string{"endpoints"}}},
			},
		},
	}
	// A fault's parameters depend on its type.
	fault := defs["Fault"].(map[string]any)
	fault["allOf"] = []any{
		ifType(FaultDelay, []string{"ms"}, []string{"code", "body"}),
		ifType(FaultStatus, []string{"code"}, []string{"ms", "jitter_ms"}),
		ifType(FaultDrop, nil, []string{"ms", "jitter_ms", "code", "body"}),
	}
	root := objectSchema(reflect.TypeOf(Config{}))
	root["$schema"] = "https://json-schema.org/draft/2020-12/schema"
	root["$id"] = SchemaID
	root["title"] = "Chokepoint rules"
	root["$defs"] = defs
	return root
}

func ifType(typ string, required, forbidden []string) map[string]any {
	then := map[string]any{}
	if len(required) > 0 {
		then["required"] = required
	}
	if len(forbidden) > 0 {
		not := make([]any, 0, len(forbidden))
		for _, f := range forbidden {
			not = append(not, map[string]any{"required": []string{f}})
		}
		then["not"] = map[string]any{"anyOf": not}
	}
	return map[string]any{
		"if":   map[string]any{"properties": map[string]any{"type": map[string]any{"const": typ}}, "required": []string{"type"}},
		"then": then,
	}
}

// objectSchema describes a struct of the rule model: one property per
// field with a yaml tag, typed from the Go type, documented and constrained
// from fieldDocs; unknown fields are refused as Decode refuses them.
func objectSchema(t reflect.Type) map[string]any {
	props := map[string]any{}
	for _, f := range ruleFields(t) {
		key := t.Name() + "." + f.name
		doc, ok := fieldDocs[key]
		if !ok {
			panic(fmt.Sprintf("config: no schema documentation for %s", key)) // caught by the tests
		}
		p := typeSchema(f.typ)
		p["description"] = doc.desc
		for k, v := range doc.kw {
			if k == "items" {
				if items, ok := p["items"].(map[string]any); ok {
					for ik, iv := range v.(map[string]any) {
						items[ik] = iv
					}
					continue
				}
			}
			p[k] = v
		}
		props[f.name] = p
	}
	s := map[string]any{
		"type":                 "object",
		"description":          typeDocs[t.Name()].desc,
		"properties":           props,
		"additionalProperties": false,
	}
	if req := typeDocs[t.Name()].required; len(req) > 0 {
		s["required"] = req
	}
	return s
}

// typeSchema maps a Go field type to its JSON Schema.
func typeSchema(t reflect.Type) map[string]any {
	if t == durationType {
		return map[string]any{"$ref": "#/$defs/duration"}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return typeSchema(t.Elem())
	case reflect.Struct:
		return map[string]any{"$ref": "#/$defs/" + t.Name()}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": typeSchema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": typeSchema(t.Elem()), "propertyNames": map[string]any{"minLength": 1}}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Int, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	}
	panic(fmt.Sprintf("config: no JSON Schema for type %s", t)) // caught by the tests
}

type ruleField struct {
	name string
	typ  reflect.Type
}

// ruleFields lists the fields of a rule struct under their YAML names.
func ruleFields(t reflect.Type) []ruleField {
	var out []ruleField
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "" || name == "-" || !f.IsExported() {
			continue
		}
		out = append(out, ruleField{name: name, typ: f.Type})
	}
	return out
}
