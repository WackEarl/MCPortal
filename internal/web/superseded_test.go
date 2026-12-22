package web

import (
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/unlock"
)

// A single-call request that a time window replaced is shown as replaced, not
// as a plain "expired".
func TestRequestPageSaysSupersededForAReplacedRequest(t *testing.T) {
	e := newEnv(t, true)
	old := e.pendingRequest(`{"to":"x"}`)
	minutes := 10
	if _, err := e.svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tool: "send", Minutes: &minutes}); err != nil {
		t.Fatal(err)
	}
	e.mustLogin()
	_, body := e.get("/unlock/r/" + old.ID)
	if !strings.Contains(body, "replaced by a time window (superseded)") {
		t.Errorf("request page of the replaced request lacks the word superseded:\n%s", body)
	}
	if strings.Contains(body, "<td>expired") {
		t.Error("request page of the replaced request says expired")
	}
}
