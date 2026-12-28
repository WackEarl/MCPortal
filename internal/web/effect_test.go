package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

func TestDecideWithoutEffectIsNotPossible(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	r, _, err := e.st.CreateRequest(t.Context(), store.UnlockRequest{
		ID: "req-open", Code: "ABC234", Bot: "alpha", Server: "open", Tool: "send", Minutes: 15, ExpiresAt: e.clk.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, body := e.get("/unlock/r/" + r.ID)
	resp, body := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrfOf(t, body)}, "action": {"grant"}, "minutes": {"15"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "Not possible") || !strings.Contains(body, "is not locked") {
		t.Errorf("grant = %d %s", resp.StatusCode, body)
	}
	if got, err := e.st.GetRequest(t.Context(), r.ID); err != nil || got.State != store.StatePending {
		t.Errorf("request = %q, %v, want pending", got.State, err)
	}
}
