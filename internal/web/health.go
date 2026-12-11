// Package web holds the plain HTTP handlers (probes, login and unlock
// pages).
package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// The probes follow approk: they answer without a sign-in, say nothing
// about the inside of the process and always use JSON.

func writeProbe(w http.ResponseWriter, code int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body) // nothing useful to do if the client went away
}

// Livez answers liveness probes (GET /livez, and the deprecated alias
// /healthz): 200 {"status":"ok"} as long as the process serves HTTP.
func Livez(w http.ResponseWriter, _ *http.Request) {
	writeProbe(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ReadyTimeout bounds the readiness check of one probe.
const ReadyTimeout = 2 * time.Second

// Readyz answers readiness probes (GET /readyz): 200 {"status":"ok"} while
// ready returns true, else 503 {"status":"not ready"}, without details.
// ready gets a context that ends after [ReadyTimeout].
func Readyz(ready func(context.Context) bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), ReadyTimeout)
		defer cancel()
		if ready(ctx) {
			writeProbe(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		writeProbe(w, http.StatusServiceUnavailable, map[string]string{"status": "not ready"})
	}
}

// Version answers GET /version with {"version":"<version>"}.
func Version(version string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeProbe(w, http.StatusOK, map[string]string{"version": version})
	}
}
