package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLivez(t *testing.T) {
	rec := httptest.NewRecorder()
	Livez(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Errorf("Livez() = %d %q, want 200 \"ok\\n\"", rec.Code, rec.Body.String())
	}
}
