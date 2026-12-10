// Package rules keeps the versioned rule set: the version in force plus a
// bounded, in-memory history of earlier versions. Applying a rule set
// validates it, assigns the next version number, compiles it and swaps it in
// atomically (proxy.SetConfig), so in-flight requests finish on the version
// they started with. Writes are optimistic: each names the version it was
// based on and is refused with a ConflictError when another write got there
// first.
package rules

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// Sources of a version.
const (
	SourceFile     = "file"     // the rules file, at start-up
	SourceSignal   = "sighup"   // the rules file, re-read on SIGHUP
	SourceAPI      = "api"      // PUT /rules
	SourceRollback = "rollback" // POST /rules/rollback/{n}
)

// Any as a base version skips the optimistic concurrency check (used for
// reloads from the rules file, which the operator triggers deliberately).
const Any = -1

// DefaultHistory is the number of versions kept when Options.History is zero.
const DefaultHistory = 50

// MaxNoteLen caps the length of a version note.
const MaxNoteLen = 200

// Version is one applied rule set. A Version and its Rules are never modified
// after they were applied.
type Version struct {
	Number  int            `json:"version"`
	Created time.Time      `json:"created_at"`
	Source  string         `json:"source"`
	Note    string         `json:"note,omitempty"`
	Rules   *config.Config `json:"-"`
}

// Applier compiles a rule set and swaps it in; *proxy.Proxy implements it.
type Applier interface {
	SetConfig(cfg *config.Config)
}

// Options configure a Store.
type Options struct {
	// History is the number of versions kept, the current one included
	// (DefaultHistory when zero).
	History int
	// Now returns the current time (time.Now when nil).
	Now func() time.Time
	// OnApply runs after each swap with the rule set now in force. Calls are
	// serialised and in version order; it must not call back into the Store.
	OnApply func(cfg *config.Config)
}

// Store holds the rule set in force and its recent history.
type Store struct {
	mu      sync.RWMutex
	target  Applier
	opts    Options
	history []*Version // oldest first; the last entry is in force
}

// ConflictError is returned when a write names a base version that is no
// longer the current one.
type ConflictError struct {
	Base, Current int
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("rules changed: based on version %d, current is %d", e.Base, e.Current)
}

// ErrNotFound is returned for a version that is not (or no longer) kept.
var ErrNotFound = errors.New("version not found")

// InvalidError lists every problem found in a rule set.
type InvalidError struct {
	// Decode is true when the document could not be decoded at all.
	Decode   bool
	Problems []string
	// Located lists the problems with the field path each concerns, where
	// one is known (decoder errors with a line, validation problems naming
	// a field); see config.Problem.
	Located []config.Problem
}

func (e *InvalidError) Error() string {
	if len(e.Problems) == 1 {
		return "invalid rules: " + e.Problems[0]
	}
	return fmt.Sprintf("invalid rules: %d problems", len(e.Problems))
}

// New applies initial (validated, numbered max(initial.Version, 1)) to
// target and returns a store holding it as the first version.
func New(target Applier, initial *config.Config, source string, opts Options) (*Store, error) {
	if opts.History <= 0 {
		opts.History = DefaultHistory
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if initial == nil {
		initial = &config.Config{}
	}
	if err := validate(initial); err != nil {
		return nil, err
	}
	s := &Store{target: target, opts: opts}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apply(initial, max(initial.Version, 1), source, "")
	return s, nil
}

// Parse decodes a rule set from YAML or JSON (JSON is valid YAML) and
// validates it. Decoding is strict (config.Decode): unknown fields, YAML
// anchors and aliases and multiple documents are refused. Durations are
// strings such as "250ms". Errors are *InvalidError.
func Parse(data []byte) (*config.Config, error) {
	cfg, _, err := ParseDocument(data)
	return cfg, err
}

// BaseVersionField is the optional top-level field of a rules document sent
// to the admin API that names the version the document is based on.
const BaseVersionField = "base_version"

// ParseDocument is Parse for a document that may also carry a top-level
// base_version field, returned separately (nil when absent).
func ParseDocument(data []byte) (*config.Config, *int, error) {
	cfg, extras, err := config.Decode(data, BaseVersionField)
	if err != nil {
		ie := &InvalidError{Decode: true, Problems: []string{err.Error()}}
		var de *config.DecodeError
		if errors.As(err, &de) {
			for _, p := range de.Problems {
				if p.Path != "" {
					ie.Located = append(ie.Located, p)
				}
			}
		}
		return nil, nil, ie
	}
	var base *int
	if n, ok := extras[BaseVersionField]; ok {
		var v int
		if err := n.Decode(&v); err != nil || v < 0 {
			return nil, nil, &InvalidError{Decode: true, Problems: []string{"base_version must be a non-negative integer"}}
		}
		base = &v
	}
	if err := validate(cfg); err != nil {
		return nil, nil, err
	}
	return cfg, base, nil
}

func validate(cfg *config.Config) error {
	err := cfg.Validate()
	if err == nil {
		return nil
	}
	var problems []string
	if j, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // splitting errors.Join's list, not matching
		for _, e := range j.Unwrap() {
			problems = append(problems, e.Error())
		}
	} else {
		problems = []string{err.Error()}
	}
	ie := &InvalidError{Problems: problems}
	for _, p := range problems {
		if path := config.PathOf(p); path != "" {
			ie.Located = append(ie.Located, config.Problem{Path: path, Message: p})
		}
	}
	return ie
}

// Current returns the version in force.
func (s *Store) Current() *Version {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.history[len(s.history)-1]
}

// Versions returns the kept versions, newest first.
func (s *Store) Versions() []*Version {
	s.mu.RLock()
	out := slices.Clone(s.history)
	s.mu.RUnlock()
	slices.Reverse(out)
	return out
}

// Get returns version n, or ErrNotFound when it is not kept.
func (s *Store) Get(n int) (*Version, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, v := range s.history {
		if v.Number == n {
			return v, nil
		}
	}
	return nil, ErrNotFound
}

// Apply validates cfg and, if base is the current version number (or Any),
// swaps it in as the next version. cfg is not modified; the version in force
// carries its own copy with Version set to the assigned number.
func (s *Store) Apply(cfg *config.Config, base int, source, note string) (*Version, error) {
	if cfg == nil {
		cfg = &config.Config{}
	}
	if err := validate(cfg); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.history[len(s.history)-1]
	if base != Any && base != cur.Number {
		return nil, &ConflictError{Base: base, Current: cur.Number}
	}
	return s.apply(cfg, cur.Number+1, source, note), nil
}

// Rollback applies the rules of kept version n again, as the next version.
func (s *Store) Rollback(n, base int, note string) (*Version, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.history[len(s.history)-1]
	if base != Any && base != cur.Number {
		return nil, &ConflictError{Base: base, Current: cur.Number}
	}
	var old *Version
	for _, v := range s.history {
		if v.Number == n {
			old = v
		}
	}
	if old == nil {
		return nil, ErrNotFound
	}
	if note == "" {
		note = fmt.Sprintf("rollback to version %d", n)
	}
	return s.apply(old.Rules, cur.Number+1, SourceRollback, note), nil
}

// apply swaps in a copy of cfg numbered n; s.mu must be held.
func (s *Store) apply(cfg *config.Config, n int, source, note string) *Version {
	c := *cfg // shallow: routes and upstreams are never modified after validation
	c.Version = n
	v := &Version{Number: n, Created: s.opts.Now().UTC(), Source: source, Note: truncate(note, MaxNoteLen), Rules: &c}
	s.target.SetConfig(&c)
	s.history = append(s.history, v)
	if extra := len(s.history) - s.opts.History; extra > 0 {
		clear(s.history[:extra])
		s.history = slices.Delete(s.history, 0, extra)
	}
	if s.opts.OnApply != nil {
		s.opts.OnApply(&c)
	}
	return v
}

// truncate cuts s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// RouteNames returns the metric and stats labels of cfg's routes (their path
// prefixes) plus extra, as a set.
func RouteNames(cfg *config.Config, extra ...string) map[string]bool {
	names := make(map[string]bool, len(cfg.Routes)+len(extra))
	for i := range cfg.Routes {
		names[cfg.Routes[i].Match.PathPrefix] = true
	}
	for _, e := range extra {
		names[e] = true
	}
	return names
}
