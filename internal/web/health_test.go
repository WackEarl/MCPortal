package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func probe(h http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec
}

func checkProbe(t *testing.T, name string, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if rec.Code != code || rec.Body.String() != body+"\n" {
		t.Errorf("%s = %d %q, want %d %q", name, rec.Code, rec.Body.String(), code, body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s Content-Type = %q, want application/json", name, ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("%s Cache-Control = %q, want no-store", name, cc)
	}
}

func TestLivez(t *testing.T) {
	checkProbe(t, "Livez", probe(http.HandlerFunc(Livez)), http.StatusOK, `{"status":"ok"}`)
}

func TestReadyz(t *testing.T) {
	ready := true
	h := Readyz(func(context.Context) bool { return ready })
	checkProbe(t, "Readyz (ready)", probe(h), http.StatusOK, `{"status":"ok"}`)
	ready = false
	checkProbe(t, "Readyz (not ready)", probe(h), http.StatusServiceUnavailable, `{"status":"not ready"}`)
}

// The check gets a deadline, so a hanging database cannot hang the probe.
func TestReadyzBoundsTheCheck(t *testing.T) {
	var deadline time.Time
	h := Readyz(func(ctx context.Context) bool {
		deadline, _ = ctx.Deadline()
		<-ctx.Done()
		return false
	})
	start := time.Now()
	rec := probe(h)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("Readyz = %d, want 503", rec.Code)
	}
	if d := deadline.Sub(start); d <= 0 || d > ReadyTimeout+time.Second {
		t.Errorf("deadline of the check = %v after the start, want about %v", d, ReadyTimeout)
	}
}

func TestVersion(t *testing.T) {
	checkProbe(t, "Version", probe(Version("1.2.3-rc1")), http.StatusOK, `{"version":"1.2.3-rc1"}`)
	checkProbe(t, "Version with a quote", probe(Version(`a"b`)), http.StatusOK, `{"version":"a\"b"}`)
}
