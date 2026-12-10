package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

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
	// Problems lists the decoder's problems with the field path each one
	// concerns, when it could be located; empty for errors without lines.
	Problems []Problem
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
		return nil, nil, &DecodeError{Err: err}
	}
	var next yaml.Node
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, nil, &DecodeError{Err: errors.New("expected a single document")}
	}
	if err := checkNodes(&doc); err != nil {
		return nil, nil, &DecodeError{Err: err}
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
		return nil, nil, &DecodeError{Err: err}
	}
	strict := yaml.NewDecoder(bytes.NewReader(raw))
	strict.KnownFields(true)
	if err := strict.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		de := &DecodeError{Err: err}
		var te *yaml.TypeError
		if errors.As(err, &te) {
			de.Problems = locate(root, raw, te.Errors)
			msgs := make([]string, len(de.Problems))
			for i, p := range de.Problems {
				msgs[i] = p.Message
			}
			de.Err = &yaml.TypeError{Errors: msgs}
		}
		return nil, nil, de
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

// Problem is one problem in a rules document with the path of the field it
// concerns, such as routes[0].rate_limit.window, when it is known.
type Problem struct {
	Path    string
	Message string
}

// locate turns the errors of the strict decoder, which name lines of the
// re-encoded tree raw, into problems that name the lines of the original
// document (root) and the field path at that line.
func locate(root *yaml.Node, raw []byte, errs []string) []Problem {
	var re yaml.Node
	if yaml.Unmarshal(raw, &re) != nil {
		return nil
	}
	enc := &re
	if enc.Kind == yaml.DocumentNode && len(enc.Content) == 1 {
		enc = enc.Content[0]
	}
	type place struct {
		path  string
		line  int
		value string // the scalar value at path, if it is one
	}
	// Every key (and sequence item) per re-encoded line, in document
	// order: in flow style one line holds several.
	at := map[int][]place{}
	mark := func(e, o, v *yaml.Node, path string) {
		val := ""
		if v != nil && v.Kind == yaml.ScalarNode {
			val = v.Value
		}
		at[e.Line] = append(at[e.Line], place{path, o.Line, val})
	}
	var walk func(e, o *yaml.Node, path string)
	walk = func(e, o *yaml.Node, path string) {
		if e == nil || o == nil || e.Kind != o.Kind || len(e.Content) != len(o.Content) {
			return
		}
		switch e.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(e.Content); i += 2 {
				p := e.Content[i].Value
				if path != "" {
					p = path + "." + p
				}
				mark(e.Content[i], o.Content[i], e.Content[i+1], p)
				walk(e.Content[i+1], o.Content[i+1], p)
			}
		case yaml.SequenceNode:
			for i := range e.Content {
				p := fmt.Sprintf("%s[%d]", path, i)
				mark(e.Content[i], o.Content[i], e.Content[i], p)
				walk(e.Content[i], o.Content[i], p)
			}
		}
	}
	walk(enc, root, "")
	out := make([]Problem, 0, len(errs))
	for _, msg := range errs {
		pr := Problem{Message: msg}
		var line int
		if _, err := fmt.Sscanf(msg, "line %d:", &line); err == nil {
			if pls := at[line]; len(pls) > 0 {
				// The decoder quotes the offending value (`many`) or names the
				// unknown field; prefer the place that matches it.
				pl := pls[0]
				for _, c := range pls {
					if (c.value != "" && strings.Contains(msg, "`"+c.value+"`")) ||
						strings.HasSuffix(c.path, "."+fieldInMessage(msg)) {
						pl = c
						break
					}
				}
				pr.Path = pl.path
				pr.Message = fmt.Sprintf("line %d:%s", pl.line, msg[len(fmt.Sprintf("line %d:", line)):])
			}
		}
		out = append(out, pr)
	}
	return out
}

// fieldInMessage returns X of a decoder message "field X not found", or "".
func fieldInMessage(msg string) string {
	_, rest, ok := strings.Cut(msg, " field ")
	if !ok {
		return "\x00"
	}
	name, _, _ := strings.Cut(rest, " ")
	return name
}

// PathOf extracts the field path a validation problem names, such as
// routes[0].rate_limit.limit for "routes[0]: rate_limit.limit must be
// positive", or "" when it names none.
func PathOf(problem string) string {
	head, rest, ok := strings.Cut(problem, ": ")
	if !ok || !pathRe.MatchString(head) {
		return ""
	}
	tok, _, _ := strings.Cut(rest, " ")
	tok = strings.TrimSuffix(tok, ":")
	if pathRe.MatchString(tok) {
		segs := strings.Split(tok, ".")
		last := segs[len(segs)-1]
		if i := strings.IndexByte(last, '['); i >= 0 {
			last = last[:i]
		}
		if knownField(last) {
			return head + "." + tok
		}
	}
	return head
}

var pathRe = regexp.MustCompile(`^[a-z_]+(\[[0-9]+\])?(\.[a-z_]+(\[[0-9]+\])?)*$`)

func knownField(name string) bool {
	for k := range fieldDocs {
		if _, f, _ := strings.Cut(k, "."); f == name {
			return true
		}
	}
	return false
}
