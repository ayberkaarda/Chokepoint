package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// GET /rules/schema serves the rule set's JSON Schema, and the rules that
// GET /rules returns validate against it: the editor can load one and check
// the other.
func TestRulesSchema(t *testing.T) {
	f := newFixture(t, Options{Token: "secret"})
	resp, body := f.do(t, call{method: "GET", path: "/rules/schema"})
	expect(t, resp, body, http.StatusUnauthorized)

	auth := map[string]string{"Authorization": "Bearer secret"}
	resp, body = f.do(t, call{method: "GET", path: "/rules/schema", header: auth})
	expect(t, resp, body, http.StatusOK)
	if ct := resp.Header.Get("Content-Type"); ct != "application/schema+json" {
		t.Errorf("content-type %q", ct)
	}
	if !bytes.Equal(body, config.Schema()) {
		t.Error("served schema differs from config.Schema")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(config.SchemaID, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(config.SchemaID)
	if err != nil {
		t.Fatal(err)
	}

	resp, body = f.do(t, call{method: "GET", path: "/rules", header: auth})
	expect(t, resp, body, http.StatusOK)
	raw := decode[map[string]json.RawMessage](t, body)["rules"]
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(inst); err != nil {
		t.Errorf("GET /rules output does not validate against the schema: %v\n%s", err, raw)
	}
}
