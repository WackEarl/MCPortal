package web

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The browser checks run internal/web/a11y/*.mjs with node and Playwright.
// Run `npm ci` and `npx playwright install chromium` in internal/web/a11y
// first; without them the tests are skipped, unless MCPORTAL_REQUIRE_AXE=1
// (the CI sets it) makes them mandatory.

func uiEnv() []string { return []string{"MCPORTAL_UI_PASSWORD=" + testPassword} }

// nodeScript returns the directory of the scripts and node, or skips.
func nodeScript(t *testing.T, module string) (dir, node string) {
	t.Helper()
	dir, err := filepath.Abs("a11y")
	if err != nil {
		t.Fatal(err)
	}
	skip := func(why string) {
		t.Helper()
		if os.Getenv("MCPORTAL_REQUIRE_AXE") == "1" {
			t.Fatal(why)
		}
		t.Skip(why + " (MCPORTAL_REQUIRE_AXE=1 makes this mandatory)")
	}
	node, err = exec.LookPath("node")
	if err != nil {
		skip("node not found")
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", module)); err != nil {
		skip("run `npm ci` in internal/web/a11y first")
	}
	return dir, node
}

func runNode(t *testing.T, dir, node string, env []string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("browser check %v failed: %v", args, err)
	}
}

// statusOptions fill the status page with known data.
func statusOptions(t *testing.T) func(*Options) {
	t.Helper()
	rel := releaseServer(t, `{"tag_name":"v99.0.0"}`, 200)
	u := NewUpdateChecker(t.Context())
	u.url = rel.URL
	u.refresh() // fill the cache now, not in the background
	return func(o *Options) {
		o.Build = Build{Version: "v9.8.7", Commit: testCommit, Date: "2026-12-13T10:20:30Z"}
		o.Updates = u
		o.Checks = func(context.Context) []Check {
			return []Check{
				{Label: "Database", State: "ok", Text: "ok"},
				{Label: "Servers", State: "ok", Text: "started"},
				{Label: "approk", State: "warn", Text: "connected, approval not required", Detail: "the unlock action does not require an approval"},
				{Label: "Webhook", State: "off", Text: "off", Detail: "no callback secret; MCPortal polls approk"},
			}
		}
	}
}

func statusServers() []ServerStatus {
	return []ServerStatus{
		{Name: "mail", Kind: "stdio", Status: "up", Since: time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), Tools: 4, ToolsKnown: true},
		{Name: "calendar", Kind: "http", Status: "sleeping"},
		{Name: "notes", Kind: "docker", Status: "down", Error: "dial tcp 10.1.2.3:9000: connection refused"},
	}
}

// TestStatusPageBrowser: every page has a link to the status page in the
// navigation, and the status page shows the build, the lights, the server
// overview and the update hint, on a phone and on a desktop, without sideways
// scrolling.
func TestStatusPageBrowser(t *testing.T) {
	dir, node := nodeScript(t, "playwright")
	e := newEnvWith(t, true, statusOptions(t))
	e.setServers(statusServers())
	runNode(t, dir, node, uiEnv(), "ui.mjs", e.srv.URL, "status")
}

// TestAccessibilityAxe runs axe-core in a real browser against the operator
// pages in the light and the dark theme, plus skip link and keyboard focus.
func TestAccessibilityAxe(t *testing.T) {
	dir, node := nodeScript(t, "@axe-core")
	e := newEnvWith(t, true, statusOptions(t))
	e.setServers(statusServers())
	req := e.pendingRequest(`{"to":"a@example.org","subject":"hello"}`)
	long := e.gate("beta", `{"text":"`+strings.Repeat("a long line of text ", 200)+`"}`)
	pages := []string{"/unlock", "/unlock/audit", "/unlock/r/" + req.ID, "/unlock/r/" + long.ID, "/servers", "/status"}
	runNode(t, dir, node, uiEnv(), append([]string{"axe.mjs", e.srv.URL}, pages...)...)
	// Arguments too large to show: a duration is required to unlock, not to deny.
	tooLarge := e.gate("gamma", tooLargeArgs())
	runNode(t, dir, node, uiEnv(), "ui.mjs", e.srv.URL, "deny", "/unlock/r/"+tooLarge.ID)
	// The sign-in page is for visitors without a session.
	runNode(t, dir, node, nil, "axe.mjs", e.srv.URL, "/login")
}
