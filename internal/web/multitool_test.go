package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// eightLongNames are as many and as long names as one request can hold.
func eightLongNames() []string {
	names := make([]string, 8)
	for i := range names {
		names[i] = fmt.Sprintf("tool_%d_", i) + strings.Repeat("x", 121)
	}
	return names
}

func TestMultiToolPagesShowEveryName(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	names := eightLongNames()
	r, _, err := e.st.CreateRequest(t.Context(), store.UnlockRequest{
		ID: "req-list", Code: "ABC234", Bot: "alpha", Server: "mail", Tools: names, Minutes: 15, ExpiresAt: e.clk.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, detail := e.get("/unlock/r/" + r.ID)
	_, overview := e.get("/unlock")
	_, live := e.get("/unlock/live")
	for page, body := range map[string]string{"request": detail, "overview": overview, "live": live} {
		for _, name := range names {
			if len(name) != 128 || !strings.Contains(body, "<code>"+name+"</code>") {
				t.Errorf("%s does not show %.10s in full", page, name)
			}
		}
		if strings.Contains(body, "<code></code>") {
			t.Errorf("%s shows an empty tool", page)
		}
	}
	if !strings.Contains(detail, "Tools (8)") || !strings.Contains(detail, "covers all 8 tools") {
		t.Error("the request page does not say how many tools are unlocked")
	}
	resp, _ := e.post("/unlock/r/"+r.ID, url.Values{"csrf": {csrfOf(t, detail)}, "action": {"grant"}, "minutes": {"15"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("grant = %d", resp.StatusCode)
	}
	if windows, err := e.svc.Windows(t.Context(), "alpha", "mail"); err != nil || len(windows) != 8 {
		t.Errorf("windows = %d, %v, want 8", len(windows), err)
	}
}

func TestMultiToolRequestForOneToolLooksAsBefore(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	r, _, err := e.st.CreateRequest(t.Context(), store.UnlockRequest{
		ID: "req-one", Code: "ABC234", Bot: "alpha", Server: "mail", Tool: "send", Minutes: 15, ExpiresAt: e.clk.Now().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, body := e.get("/unlock/r/" + r.ID); !strings.Contains(body, `<th scope="row">Tool</th>`) || !strings.Contains(body, "<code>send</code>") || strings.Contains(body, "covers all") {
		t.Errorf("page = %s", body)
	}
}
