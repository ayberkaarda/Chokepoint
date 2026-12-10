package bench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeAdmin applies PUTs whose If-Match names the current version and
// remembers which document is in force; the data plane answers the probe
// with 200 or 404 depending on it.
type fakeAdmin struct {
	mu      sync.Mutex
	version int
	doc     string
	stale   bool // a broken proxy: versions advance, the data plane never switches
}

func (f *fakeAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		if r.Header.Get("If-Match") != `"`+strconv.Itoa(f.version)+`"` {
			w.Header().Set("ETag", `"`+strconv.Itoa(f.version)+`"`)
			w.WriteHeader(http.StatusConflict)
			return
		}
		buf := make([]byte, 16)
		n, _ := r.Body.Read(buf)
		f.version++
		if !f.stale {
			f.doc = string(buf[:n])
		}
	}
	w.Header().Set("ETag", `"`+strconv.Itoa(f.version)+`"`)
}

func (f *fakeAdmin) probe(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.doc == "without" {
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestRunReloadsProbesEachSwitch(t *testing.T) {
	for _, stale := range []bool{false, true} {
		fa := &fakeAdmin{version: 1, doc: "with", stale: stale}
		admin := httptest.NewServer(fa)
		plane := httptest.NewServer(http.HandlerFunc(fa.probe))
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		res := RunReloads(ctx, admin.Client(), ReloadSpec{
			Admin: admin.URL, Token: "tok", Every: 10 * time.Millisecond,
			Docs:  [][]byte{[]byte("without"), []byte("with")},
			Probe: plane.URL + "/extra", Expect: []int{http.StatusNotFound, http.StatusOK}, ProbeClient: plane.Client(),
		})
		cancel()
		admin.Close()
		plane.Close()
		if res.Applied < 5 || res.Failed != 0 || res.LastVersion-res.FirstVersion != int(res.Applied) {
			t.Fatalf("stale=%v: %+v", stale, res)
		}
		switch {
		case !stale && (res.ProbeMismatched != 0 || res.ProbeMatched != res.Applied):
			t.Errorf("working proxy: %+v", res)
		case stale && res.ProbeMismatched == 0:
			t.Errorf("a proxy that never switches went unnoticed: %+v", res)
		}
	}
}
