package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// ruleTypes are the structs of the rule model, reached from Config.
func ruleTypes() []reflect.Type {
	seen := map[reflect.Type]bool{}
	var out []reflect.Type
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || t == durationType || seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
		for _, f := range ruleFields(t) {
			walk(f.typ)
		}
	}
	walk(reflect.TypeOf(Config{}))
	return out
}

// The schema documents every field of the rule model and nothing else:
// adding, renaming or removing a field without updating fieldDocs fails here.
func TestSchemaCoversRuleModel(t *testing.T) {
	fields := map[string]bool{}
	for _, rt := range ruleTypes() {
		if _, ok := typeDocs[rt.Name()]; !ok {
			t.Errorf("typeDocs has no entry for %s", rt.Name())
		}
		for _, f := range ruleFields(rt) {
			key := rt.Name() + "." + f.name
			fields[key] = true
			if d, ok := fieldDocs[key]; !ok || d.desc == "" {
				t.Errorf("fieldDocs has no description for %s", key)
			}
		}
		for _, req := range typeDocs[rt.Name()].required {
			if !fields[rt.Name()+"."+req] {
				t.Errorf("%s requires %q, which is not a field", rt.Name(), req)
			}
		}
	}
	for key := range fieldDocs {
		if !fields[key] {
			t.Errorf("fieldDocs documents %s, which is not a field of the rule model", key)
		}
	}
	for name := range typeDocs {
		found := false
		for _, rt := range ruleTypes() {
			found = found || rt.Name() == name
		}
		if !found {
			t.Errorf("typeDocs documents %s, which is not a type of the rule model", name)
		}
	}
	var v map[string]any
	if err := json.Unmarshal(Schema(), &v); err != nil {
		t.Fatal(err)
	}
	if v["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Errorf("$schema %v", v["$schema"])
	}
}

func compiledSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(Schema()))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(SchemaID, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(SchemaID)
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return s
}

// instance converts a YAML rules document into the JSON value the schema
// sees (the dashboard's editor holds the same JSON).
func instance(t *testing.T, doc string) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

const fullRules = `
version: 7
upstreams:
  a: { url: "http://a:1" }
  b: { endpoints: ["http://b:1", "https://b:2"] }
  c: http://c:1
  d: ["http://d:1"]
routes:
  - match: { path_prefix: /orders, method: [GET, POST] }
    upstream: a
    timeout: 2s
    body_timeout: 1m30s
    rate_limit: { algo: sliding_window, limit: 100, window: 1s, key: "header:X-Api-Key" }
    breaker: { error_rate: 0.5, min_requests: 20, open_for: 10s }
    faults:
      - { type: delay, ms: 300, jitter_ms: 50, probability: 0.1 }
      - { type: status, code: 503, body: "busy", probability: 0.02 }
      - { type: drop, probability: 0.001 }
  - match: { path_prefix: /catalog }
    upstream: b
    retry: { attempts: 3, budget_ratio: 0.1, min_per_second: 5, on: [connect_error, "503"], backoff: 25ms }
    hedge: { after: p95, max_extra: 2, budget_ratio: 0.05, min_delay: 5ms, max_delay: 500ms }
  - match: { path_prefix: /fixed }
    upstream: "http://e:1"
    hedge: { after: 50ms }
    rate_limit: { algo: token_bucket, limit: 5, window: 10s, key: ip }
  - match: { path_prefix: / }
    upstream: c
`

func TestSchemaAcceptsValidRules(t *testing.T) {
	s := compiledSchema(t)
	docs := map[string]string{"full": fullRules, "empty": "version: 0\nroutes: []\n"}
	b, err := os.ReadFile(filepath.Join("testdata", "rules.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	docs["testdata"] = string(b)
	for name, doc := range docs {
		if _, err := Parse(strings.NewReader(doc)); err != nil {
			t.Fatalf("%s: Parse: %v", name, err)
		}
		if err := s.Validate(instance(t, doc)); err != nil {
			t.Errorf("%s: valid rules refused by the schema: %v", name, err)
		}
	}
}

// Each document breaks one rule that the schema can express; Parse must
// refuse it too, so schema and validation agree.
func TestSchemaRefusesWhatValidateRefuses(t *testing.T) {
	s := compiledSchema(t)
	route := func(extra string) string {
		return "routes:\n  - match: { path_prefix: /x }\n    upstream: http://a:1\n" + extra
	}
	cases := map[string]string{
		"unknown top-level field":  "version: 1\nroutez: []\n",
		"negative version":         "version: -1\n",
		"prefix without slash":     "routes:\n  - match: { path_prefix: x }\n    upstream: http://a:1\n",
		"missing upstream":         "routes:\n  - match: { path_prefix: /x }\n",
		"unknown method":           "routes:\n  - match: { path_prefix: /x, method: [FETCH] }\n    upstream: http://a:1\n",
		"unknown route field":      route("    retries: 3\n"),
		"bad algo":                 route("    rate_limit: { algo: leaky, limit: 1, window: 1s }\n"),
		"zero limit":               route("    rate_limit: { algo: token_bucket, limit: 0, window: 1s }\n"),
		"window not a duration":    route("    rate_limit: { algo: token_bucket, limit: 1, window: 10 }\n"),
		"bad key":                  route("    rate_limit: { algo: token_bucket, limit: 1, window: 1s, key: cookie }\n"),
		"error rate above 1":       route("    breaker: { error_rate: 1.5, min_requests: 1, open_for: 1s }\n"),
		"breaker missing open_for": route("    breaker: { error_rate: 0.5, min_requests: 1 }\n"),
		"probability above 1":      route("    faults: [{ type: drop, probability: 2 }]\n"),
		"unknown fault type":       route("    faults: [{ type: explode, probability: 1 }]\n"),
		"delay without ms":         route("    faults: [{ type: delay, probability: 1 }]\n"),
		"delay too long":           route("    faults: [{ type: delay, ms: 70000, probability: 1 }]\n"),
		"status without code":      route("    faults: [{ type: status, probability: 1 }]\n"),
		"status code 1xx":          route("    faults: [{ type: status, code: 101, probability: 1 }]\n"),
		"drop with code":           route("    faults: [{ type: drop, code: 500, probability: 1 }]\n"),
		"delay with body":          route("    faults: [{ type: delay, ms: 5, body: x, probability: 1 }]\n"),
		"too many attempts":        route("    retry: { attempts: 9, budget_ratio: 0.1 }\n"),
		"zero budget":              route("    retry: { attempts: 2, budget_ratio: 0 }\n"),
		"retry on 404":             route("    retry: { attempts: 2, budget_ratio: 0.1, on: [\"404\"] }\n"),
		"hedge after p20":          route("    hedge: { after: p20 }\n"),
		"hedge after nonsense":     route("    hedge: { after: soon }\n"),
		"hedge three extra":        route("    hedge: { after: p95, max_extra: 3 }\n"),
		"upstream not a URL":       "upstreams:\n  a: { url: ftp://a }\nroutes: []\n",
		"upstream unknown key":     "upstreams:\n  a: { host: a }\nroutes: []\n",
		"upstream empty":           "upstreams:\n  a: {}\nroutes: []\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(doc)); err == nil {
				t.Errorf("Parse accepted it")
			}
			if err := s.Validate(instance(t, doc)); err == nil {
				t.Errorf("the schema accepted it")
			}
		})
	}
}

// Edge cases where the schema and the validator must agree both ways.
func TestSchemaAgreesWithValidateOnEdges(t *testing.T) {
	s := compiledSchema(t)
	doc := func(timeout, url string) string {
		return "upstreams:\n  a: { url: \"" + url + "\" }\nroutes:\n  - match: { path_prefix: /x }\n    upstream: a\n    timeout: \"" + timeout + "\"\n"
	}
	for _, c := range []struct{ timeout, url string }{
		{"+1s", "http://a:1"}, {"1s", "HTTP://a:1"}, {"1s", "Https://a"}, {"0", "http://a"},
		{".5s", "http://a"}, {"1h30m", "http://a/base"}, {"1.5h", "http://a?x=1"},
		{"-1s", "http://a"}, {"1d", "http://a"}, {"10", "http://a"}, {"00", "http://a"},
		{"1s", "ftp://a"}, {"1s", "http:///x"}, {"1s", "http://"},
	} {
		d := doc(c.timeout, c.url)
		_, perr := Parse(strings.NewReader(d))
		serr := s.Validate(instance(t, d))
		if (perr == nil) != (serr == nil) {
			t.Errorf("timeout %q url %q: Parse error %v, schema error %v", c.timeout, c.url, perr, serr)
		}
	}
	for _, after := range []string{"p50", "P95", "p50.", "p99", "p99.9", "p99.90", "p49", "p99.91", "p99.95", "p100", "+50ms", "50ms", "-5ms", "soon"} {
		d := "routes:\n  - match: { path_prefix: /x, method: [GET] }\n    upstream: http://a\n    hedge: { after: \"" + after + "\" }\n"
		_, perr := Parse(strings.NewReader(d))
		serr := s.Validate(instance(t, d))
		if (perr == nil) != (serr == nil) {
			t.Errorf("hedge after %q: Parse error %v, schema error %v", after, perr, serr)
		}
	}
}
