// Package web holds the plain HTTP handlers (health; later login and
// unlock pages).
package web

import "net/http"

// Livez answers liveness probes. It only says that the process serves HTTP.
func Livez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("ok\n")) // nothing useful to do if the client went away
}
