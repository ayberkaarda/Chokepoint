package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
)

// DefaultMaxScenario caps a load scenario document (bytes).
const DefaultMaxScenario = 256 << 10

func (a *API) loadgenRoutes() {
	open := a.mux.HandleFunc
	guarded := func(pattern string, h http.HandlerFunc) { a.mux.Handle(pattern, a.guard(h)) }
	guarded("POST /loadgen/runs", a.startRun)
	open("GET /loadgen/runs", a.listRuns)
	open("GET /loadgen/runs/{id}", a.getRun)
	guarded("POST /loadgen/runs/{id}/stop", a.stopRun)
	open("GET /loadgen/runs/{id}/report.html", a.runReportHTML)
	open("GET /loadgen/compare", a.compareRuns)
	open("GET /loadgen/compare.html", a.compareHTML)
}

// loadgen returns the manager, answering 404 when the load generator is off.
func (a *API) loadgen(w http.ResponseWriter) (*loadgen.Manager, bool) {
	if a.opts.Loadgen == nil {
		writeError(w, http.StatusNotFound, "the load generator is disabled", "start the proxy with CHOKEPOINT_LOADGEN=true")
		return nil, false
	}
	return a.opts.Loadgen, true
}

// runInfo is one entry of GET /loadgen/runs.
type runInfo struct {
	loadgen.Progress
	Created time.Time  `json:"created"`
	Started *time.Time `json:"started,omitempty"`
	Ended   *time.Time `json:"ended,omitempty"`
	Target  string     `json:"target"`
	Path    string     `json:"path"`
}

func (a *API) startRun(w http.ResponseWriter, r *http.Request) {
	m, ok := a.loadgen(w)
	if !ok {
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "a scenario is a JSON document (Content-Type: application/json)")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, DefaultMaxScenario))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "scenario too large", "the limit is 256 KiB")
			return
		}
		writeError(w, http.StatusBadRequest, "could not read the scenario")
		return
	}
	var sc loadgen.Scenario
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sc); err != nil {
		writeError(w, http.StatusBadRequest, "invalid scenario JSON", err.Error())
		return
	}
	if dec.More() {
		writeError(w, http.StatusBadRequest, "invalid scenario JSON", "trailing data after the scenario")
		return
	}
	run, err := m.Start(sc)
	var ve *loadgen.ValidationError
	switch {
	case errors.As(err, &ve):
		writeError(w, http.StatusUnprocessableEntity, "invalid scenario", ve.Problems...)
		return
	case errors.Is(err, loadgen.ErrBusy):
		var running []string
		for _, p := range m.Active() {
			running = append(running, p.ID)
		}
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusConflict, err.Error(), running...)
		return
	case errors.Is(err, loadgen.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.opts.Log.Info("load run started", "id", run.ID(), "name", sc.Name, "path", sc.Path, "target", sc.Target)
	w.Header().Set("Location", "/loadgen/runs/"+run.ID())
	writeJSON(w, http.StatusCreated, run.Report())
}

func (a *API) listRuns(w http.ResponseWriter, _ *http.Request) {
	m, ok := a.loadgen(w)
	if !ok {
		return
	}
	runs := m.List()
	out := make([]runInfo, 0, len(runs))
	for _, run := range runs {
		rep := run.Report()
		out = append(out, runInfo{
			Progress: rep.Progress, Created: rep.Created, Started: rep.Started, Ended: rep.Ended,
			Target: rep.Target, Path: rep.Scenario.Path,
		})
	}
	lim := m.Limits()
	writeJSON(w, http.StatusOK, map[string]any{
		"runs": out,
		"limits": map[string]any{
			"max_rps": lim.MaxRPS, "max_concurrency": lim.MaxConcurrency,
			"max_duration_s": lim.MaxDuration.Seconds(), "max_runs": lim.MaxRuns, "history": lim.History,
		},
	})
}

func (a *API) getRun(w http.ResponseWriter, r *http.Request) {
	m, ok := a.loadgen(w)
	if !ok {
		return
	}
	run, ok := m.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such load run")
		return
	}
	writeJSON(w, http.StatusOK, run.Report())
}

func (a *API) stopRun(w http.ResponseWriter, r *http.Request) {
	m, ok := a.loadgen(w)
	if !ok {
		return
	}
	run, ok := m.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such load run")
		return
	}
	run.Stop()
	// Stopping cancels requests in flight, so the run ends promptly; wait a
	// little so the answer is usually the final report.
	select {
	case <-run.Done():
	case <-time.After(2 * time.Second):
	case <-r.Context().Done():
		return
	}
	writeJSON(w, http.StatusOK, run.Report())
}
