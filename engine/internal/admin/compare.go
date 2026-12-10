package admin

import (
	"bytes"
	"net/http"
	"time"

	"github.com/ayberkaarda/chokepoint/engine/internal/loadgen"
)

// pair looks up the runs named by the a and b query parameters, answering
// 400 or 404 itself when it cannot.
func (a *API) pair(w http.ResponseWriter, r *http.Request) (*loadgen.Report, *loadgen.Report, bool) {
	m, ok := a.loadgen(w)
	if !ok {
		return nil, nil, false
	}
	q := r.URL.Query()
	ida, idb := q.Get("a"), q.Get("b")
	if ida == "" || idb == "" {
		writeError(w, http.StatusBadRequest, "name two runs to compare", "use ?a=<run id>&b=<run id>")
		return nil, nil, false
	}
	var missing []string
	ra, okA := m.Get(ida)
	if !okA {
		missing = append(missing, "a: no run "+ida+" in memory")
	}
	rb, okB := m.Get(idb)
	if !okB {
		missing = append(missing, "b: no run "+idb+" in memory")
	}
	if len(missing) > 0 {
		writeError(w, http.StatusNotFound, "no such load run", append(missing, "only the newest CHOKEPOINT_LOADGEN_HISTORY finished runs are kept, in memory")...)
		return nil, nil, false
	}
	return ra.Report(), rb.Report(), true
}

func (a *API) compareRuns(w http.ResponseWriter, r *http.Request) {
	ra, rb, ok := a.pair(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, loadgen.Compare(ra, rb))
}

func (a *API) compareHTML(w http.ResponseWriter, r *http.Request) {
	ra, rb, ok := a.pair(w, r)
	if !ok {
		return
	}
	writeReportHTML(w, r, "chokepoint-compare-"+ra.ID+"-"+rb.ID+".html", ra, rb)
}

func (a *API) runReportHTML(w http.ResponseWriter, r *http.Request) {
	m, ok := a.loadgen(w)
	if !ok {
		return
	}
	run, ok := m.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "no such load run")
		return
	}
	rep := run.Report()
	writeReportHTML(w, r, "chokepoint-run-"+rep.ID+".html", rep, nil)
}

// writeReportHTML renders a self-contained report under a policy that lets
// nothing load or run but its own style sheet. With ?download=1 it is sent
// as an attachment. Run ids are hex, so the file name needs no quoting.
func writeReportHTML(w http.ResponseWriter, r *http.Request, file string, ra, rb *loadgen.Report) {
	var buf bytes.Buffer
	if err := loadgen.WriteHTML(&buf, ra, rb, time.Now()); err != nil {
		writeError(w, http.StatusInternalServerError, "could not render the report")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", loadgen.ReportCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	if r.URL.Query().Get("download") == "1" {
		h.Set("Content-Disposition", `attachment; filename="`+file+`"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
