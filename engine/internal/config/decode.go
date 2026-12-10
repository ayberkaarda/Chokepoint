package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"go.yaml.in/yaml/v3"
)

// Size limits of one rule set. They bound the memory a rules document can
// make the proxy spend, together with the refusal of YAML aliases (see
// Decode): without them a few kilobytes of anchors and aliases expand into
// millions of endpoints.
const (
	MaxRoutes    = 1000
	MaxUpstreams = 1000
	MaxEndpoints = 64 // per upstream
	MaxMethods   = 16 // per route
	MaxFaults    = 16 // per route
	MaxProblems  = 50 // validation problems reported; the rest are counted
	// maxDecodeNodes bounds the YAML tree: the largest rule set the limits
	// allow is well below it.
	maxDecodeNodes     = 1 << 17
	maxDecodeNodeDepth = 64
	// maxDecodeItems bounds one sequence (items) or mapping (pairs), at
	// twice the longest legitimate ones (routes, upstreams), so that a list
	// just over a limit still gets Validate's precise message.
	maxDecodeItems = 2 * max(MaxRoutes, MaxUpstreams)
)

// DecodeError reports a rules document that could not be decoded at all
// (malformed YAML or JSON, an unknown field, an alias, several documents).
type DecodeError struct {
	Err error
}

func (e *DecodeError) Error() string { return "decode rules: " + e.Err.Error() }

func (e *DecodeError) Unwrap() error { return e.Err }

// Decode strictly decodes one rules document from YAML or JSON (JSON is
// valid YAML) without validating it. It refuses anchors and aliases, unknown
// fields and more than one document. Top-level keys listed in extra are not
// part of the rule set: they are removed before decoding and returned, so a
// caller can accept request fields such as base_version next to the rules.
func Decode(data []byte, extra ...string) (*Config, map[string]*yaml.Node, error) {
	var cfg Config
	if len(bytes.TrimSpace(data)) == 0 {
		return &cfg, nil, nil
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return &cfg, nil, nil // only comments
		}
		return nil, nil, &DecodeError{err}
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, nil, &DecodeError{errors.New("expected a single document")}
	}
	if err := checkNodes(&doc); err != nil {
		return nil, nil, &DecodeError{err}
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	extras := map[string]*yaml.Node{}
	if root.Kind == yaml.MappingNode && len(extra) > 0 {
		kept := root.Content[:0:0]
		for i := 0; i+1 < len(root.Content); i += 2 {
			k, v := root.Content[i], root.Content[i+1]
			if isOneOf(k.Value, extra) {
				extras[k.Value] = v
				continue
			}
			kept = append(kept, k, v)
		}
		root.Content = kept
	}
	// Re-encode the checked tree and decode it strictly: yaml.v3 rejects
	// unknown fields only when decoding from a Decoder.
	raw, err := yaml.Marshal(root)
	if err != nil {
		return nil, nil, &DecodeError{err}
	}
	strict := yaml.NewDecoder(bytes.NewReader(raw))
	strict.KnownFields(true)
	if err := strict.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, &DecodeError{err}
	}
	return &cfg, extras, nil
}

func isOneOf(s string, list []string) bool {
	for _, l := range list {
		if s == l {
			return true
		}
	}
	return false
}

// checkNodes refuses anchors and aliases and bounds the size and depth of
// the tree and the length of every list and mapping, before anything is
// re-encoded or decoded into rules.
func checkNodes(root *yaml.Node) error {
	type item struct {
		n     *yaml.Node
		depth int
	}
	stack := []item{{root, 0}}
	count := 0
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		count++
		switch {
		case count > maxDecodeNodes:
			return errors.New("document too large")
		case it.depth > maxDecodeNodeDepth:
			return errors.New("document nested too deeply")
		case it.n.Kind == yaml.AliasNode || it.n.Anchor != "":
			return fmt.Errorf("line %d: YAML anchors and aliases are not allowed in rules", it.n.Line)
		case it.n.Kind == yaml.SequenceNode && len(it.n.Content) > maxDecodeItems,
			it.n.Kind == yaml.MappingNode && len(it.n.Content) > 2*maxDecodeItems:
			return fmt.Errorf("line %d: list or mapping longer than %d entries", it.n.Line, maxDecodeItems)
		}
		for _, c := range it.n.Content {
			stack = append(stack, item{c, it.depth + 1})
		}
	}
	return nil
}
