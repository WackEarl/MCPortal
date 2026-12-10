package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The pages share the header of the approval UI: skip link, logo (one file
// per theme), and the sun/moon theme toggle driven by an external script.
func TestHeaderHasLogoAndThemeToggle(t *testing.T) {
	e := newEnv(t, true)
	e.mustLogin()
	for _, path := range []string{"/login", "/unlock"} {
		resp, body := e.get(path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", path, resp.StatusCode)
		}
		for _, want := range []string{
			`<a href="#main" class="skip-link">`,
			`<main id="main"`,
			`<header class="topbar">`,
			`src="/static/logo.svg"`,
			`src="/static/logo-dark.svg"`,
			`id="theme-toggle"`,
			`<script src="/static/theme.js"></script>`,
			`rel="icon" href="/static/icon.svg"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s: page lacks %s", path, want)
			}
		}
		// CSP forbids inline scripts: every script tag must load a file.
		for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(body, -1) {
			if !strings.Contains(tag, `src="/static/`) {
				t.Errorf("GET %s: inline script %s", path, tag)
			}
		}
		if strings.Contains(body, " style=") || strings.Contains(body, " onclick=") {
			t.Errorf("GET %s: inline style or event handler", path)
		}
	}
	for _, path := range []string{"/static/theme.js", "/static/logo.svg", "/static/logo-dark.svg", "/static/icon.svg"} {
		if resp, _ := e.get(path); resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s = %d", path, resp.StatusCode)
		}
	}
}

// The theme script keeps the choice in localStorage and falls back to the
// browser's colour scheme; the stylesheet applies both the system preference
// and an explicit data-theme.
func TestThemeToggleScriptAndStyles(t *testing.T) {
	_, js := newEnv(t, true).get("/static/theme.js")
	for _, want := range []string{`"mcportal-theme"`, "localStorage.getItem", "localStorage.setItem", `matchMedia("(prefers-color-scheme: dark)")`, "dataset.theme", `"storage"`} {
		if !strings.Contains(js, want) {
			t.Errorf("theme.js lacks %s", want)
		}
	}
	_, css := newEnv(t, true).get("/static/style.css")
	for _, want := range []string{`:root[data-theme="dark"]`, `:root:not([data-theme="light"])`, "html.js .theme-toggle", "button.primary", "button.danger"} {
		if !strings.Contains(css, want) {
			t.Errorf("style.css lacks %s", want)
		}
	}
}
