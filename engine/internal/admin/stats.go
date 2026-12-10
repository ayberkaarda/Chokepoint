package admin

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/rules"
	"github.com/ayberkaarda/chokepoint/engine/internal/stats"
)

// liveRoutes returns the route labels to report: the routes in force (even
// without traffic) plus the unmatched label when it has data. Labels of
// removed routes are not reported even if a late request recorded one.
func (a *API) liveRoutes() []string {
	names := rules.RouteNames(a.store.Current().Rules)
	if a.opts.Unmatched != "" && slices.Contains(a.stats.Routes(), a.opts.Unmatched) {
		names[a.opts.Unmatched] = true
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// snapshot is the stats engine's snapshot of a route with its breaker.
func (a *API) snapshot(name string, window time.Duration) stats.Snapshot {
	s := a.stats.Snapshot(name, window)
	if a.opts.Breakers != nil {
		if state, retryIn, ok := a.opts.Breakers(name); ok {
			s.Breaker = &stats.Breaker{State: state, RetryInS: retryIn.Seconds()}
		}
	}
	return s
}

// statsWindow parses ?window= (a Go duration such as 10s, 1m or 5m), bounded
// to [1s, StatsHistory].
func (a *API) statsWindow(r *http.Request) (time.Duration, error) {
	raw := r.URL.Query().Get("window")
	if raw == "" {
		return DefaultWindow, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Second || d > a.opts.StatsHistory {
		return 0, fmt.Errorf("window must be a duration from 1s to %s", a.opts.StatsHistory)
	}
	return d, nil
}

func (a *API) allStats(w http.ResponseWriter, r *http.Request) {
	window, err := a.statsWindow(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	routes := a.liveRoutes()
	snaps := make([]stats.Snapshot, 0, len(routes))
	for _, name := range routes {
		snaps = append(snaps, a.snapshot(name, window))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rules_version": a.store.Current().Number,
		"window_s":      window.Seconds(),
		"routes":        snaps,
	})
}

// routeName resolves the {route} path segment. Route labels are path
// prefixes, so clients send them escaped ("%2Forders"); a missing leading
// slash is added ("orders" is "/orders") except for the unmatched label.
// ok is false when the route is neither in force nor has data.
func (a *API) routeName(r *http.Request) (string, bool) {
	name := r.PathValue("route")
	if name != a.opts.Unmatched && !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return name, slices.Contains(a.liveRoutes(), name)
}

func (a *API) routeStats(w http.ResponseWriter, r *http.Request) {
	name, ok := a.routeName(r)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown route", name)
		return
	}
	window, err := a.statsWindow(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, a.snapshot(name, window))
}

func (a *API) routeSeries(w http.ResponseWriter, r *http.Request) {
	name, ok := a.routeName(r)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown route", name)
		return
	}
	limit := int(a.opts.StatsHistory / time.Second)
	seconds := 60
	if raw := r.URL.Query().Get("seconds"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > limit {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("seconds must be an integer from 1 to %d", limit))
			return
		}
		seconds = n
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"route":  name,
		"points": a.stats.Series(name, seconds),
	})
}
