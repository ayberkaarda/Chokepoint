package proxy

import (
	"net/url"
	"slices"
	"sync/atomic"
)

// Pool is the set of endpoints behind one named upstream. Endpoints are picked
// in round-robin order; connections are pooled by the shared transport.
type Pool struct {
	name      string
	endpoints []*url.URL
	next      atomic.Uint64
}

// NewPool returns a pool over endpoints (at least one for Next to succeed).
func NewPool(name string, endpoints []*url.URL) *Pool {
	return &Pool{name: name, endpoints: endpoints}
}

// newPoolFromStrings parses raw URLs, skipping any that do not parse (the
// config validator rejects those before they get here). It returns nil when
// nothing is left.
func newPoolFromStrings(name string, raw []string) *Pool {
	eps := make([]*url.URL, 0, len(raw))
	for _, s := range raw {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			eps = append(eps, u)
		}
	}
	if len(eps) == 0 {
		return nil
	}
	return NewPool(name, eps)
}

// Name is the upstream name the pool was built for.
func (p *Pool) Name() string { return p.name }

// Endpoints returns the endpoint list; callers must not modify it.
func (p *Pool) Endpoints() []*url.URL { return p.endpoints }

// Next returns the next endpoint in round-robin order, or nil for an empty pool.
func (p *Pool) Next() *url.URL {
	n := uint64(len(p.endpoints))
	switch n {
	case 0:
		return nil
	case 1:
		return p.endpoints[0]
	}
	return p.endpoints[(p.next.Add(1)-1)%n]
}

// NextExcept returns the next endpoint in round-robin order that is not in
// avoid, or the plain next endpoint when every endpoint is in avoid. Retries
// and hedged attempts use it to reach a different endpoint than the attempts
// before them whenever the pool has one.
func (p *Pool) NextExcept(avoid []*url.URL) *url.URL {
	n := len(p.endpoints)
	if n <= 1 || len(avoid) == 0 {
		return p.Next()
	}
	for range n {
		u := p.Next()
		if !slices.Contains(avoid, u) {
			return u
		}
	}
	return p.Next()
}
