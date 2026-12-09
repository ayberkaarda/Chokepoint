// Package admin serves the control-plane API.
package admin

import (
	"encoding/json"
	"net/http"

	"github.com/ayberkaarda/chokepoint/engine/internal/config"
)

// RulesSource returns the rule set currently in force.
type RulesSource func() *config.Config

// Handler returns the admin API mux.
func Handler(rules RulesSource) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /rules", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, rules())
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
