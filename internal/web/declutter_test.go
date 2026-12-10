package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

func TestOverviewIsCompact(t *testing.T) {
	e := newEnv(t, true)
	r := e.pendingRequest(`{"secret_argument":"model wrote this"}`)
	e.mustLogin()
	_, body := e.get("/unlock")
	for _, want := range []string{r.Code, ">Decide<", `class="disclosure"`, `href="/unlock/audit">Full log<`, "Recent activity"} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	for _, unwanted := range []string{"model wrote this", "written by the model", "<pre", "ip=", "<th>Server</th>", "<th>Wish</th>"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("overview still shows %q", unwanted)
		}
	}
	// The arguments are on the request page.
	_, detail := e.get("/unlock/r/" + r.ID)
	if !strings.Contains(detail, "model wrote this") {
		t.Error("request page lacks the arguments")
	}
}

func TestOverviewShowsOnlyFiveAuditEntries(t *testing.T) {
	e := newEnv(t, true)
	for i := range 8 {
		if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: "operator", Event: fmt.Sprintf("event_%d", i), Detail: "ip=192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
	}
	e.mustLogin()
	_, body := e.get("/unlock")
	if n := strings.Count(body, `class="activity-event"`); n != 5 {
		t.Errorf("overview shows %d audit entries, want 5", n)
	}
	if strings.Contains(body, "ip=192.0.2.1") {
		t.Error("overview shows the IP / detail of audit entries")
	}
}

func TestAuditLogPage(t *testing.T) {
	e := newEnv(t, true)
	for i := range 120 {
		if err := e.st.Audit(t.Context(), store.AuditEntry{Actor: "operator", Event: fmt.Sprintf("event_%03d", i), Detail: "ip=192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
	}
	// Without a session it leads to the login and back to the log.
	resp, _ := e.get("/unlock/audit")
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "next=%2Funlock%2Faudit") {
		t.Errorf("GET /unlock/audit without session = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	e.mustLogin()
	resp, body := e.get("/unlock/audit")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /unlock/audit = %d", resp.StatusCode)
	}
	if n := strings.Count(body, `data-label="Event"`); n != 50 {
		t.Errorf("page 1 has %d entries, want 50", n)
	}
	for _, want := range []string{"ip=192.0.2.1", `href="/unlock/audit?page=2">Older<`} {
		if !strings.Contains(body, want) {
			t.Errorf("audit page lacks %q", want)
		}
	}
	if strings.Contains(body, ">Newer<") {
		t.Error("page 1 offers Newer")
	}
	_, body = e.get("/unlock/audit?page=3")
	if strings.Contains(body, ">Older<") || !strings.Contains(body, ">Newer<") {
		t.Errorf("last page: older=%v newer=%v", strings.Contains(body, ">Older<"), strings.Contains(body, ">Newer<"))
	}
	for _, bad := range []string{"0", "-1", "abc", "1.5"} {
		if resp, _ := e.get("/unlock/audit?page=" + bad); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("page=%s = %d, want 400", bad, resp.StatusCode)
		}
	}
}

func TestAuditLogOffWithoutPassword(t *testing.T) {
	e := newEnv(t, false)
	if resp, _ := e.get("/unlock/audit"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /unlock/audit without password = %d, want 404", resp.StatusCode)
	}
}

func TestLeftText(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "expired"},
		{20 * time.Second, "<1 min left"},
		{time.Minute, "1 min left"},
		{27*time.Minute + 10*time.Second, "28 min left"},
		{3*time.Hour + 5*time.Minute, "3 h 5 min left"},
	} {
		if got := leftText(now, now.Add(tc.d)); got != tc.want {
			t.Errorf("leftText(+%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestFontAssets(t *testing.T) {
	e := newEnv(t, true)
	for _, f := range []string{"Poppins-500.woff2", "Poppins-600.woff2", "DMSans-var.woff2", "JetBrainsMono-var.woff2"} {
		resp, body := e.get("/static/fonts/" + f)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d", f, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); ct != "font/woff2" {
			t.Errorf("%s Content-Type = %q, want font/woff2", f, ct)
		}
		if !strings.HasPrefix(body, "wOF2") {
			t.Errorf("%s is not a woff2 file", f)
		}
	}
	for _, f := range []string{"Poppins-OFL.txt", "DMSans-OFL.txt", "JetBrainsMono-OFL.txt"} {
		resp, body := e.get("/static/fonts/" + f)
		if resp.StatusCode != http.StatusOK || !strings.Contains(body, "SIL Open Font License, Version 1.1") {
			t.Errorf("license %s: %d", f, resp.StatusCode)
		}
	}
	_, css := e.get("/static/style.css")
	for _, want := range []string{`url("/static/fonts/Poppins-600.woff2")`, `url("/static/fonts/DMSans-var.woff2")`, `url("/static/fonts/JetBrainsMono-var.woff2")`} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks %s", want)
		}
	}
	resp, _ := e.get("/login")
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "font-src 'self'") || strings.Contains(csp, "unsafe") || strings.Contains(csp, "data:") {
		t.Errorf("CSP = %q", csp)
	}
}
