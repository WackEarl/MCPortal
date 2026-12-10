package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestHealthcheckCLI(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"a": {"command": "x"}}}`)
	_, base, _ := startServe(t, cfg)
	listen := strings.TrimPrefix(base, "http://")
	env := func(k string) string { return map[string]string{"MCPORTAL_LISTEN": listen}[k] }
	var errOut bytes.Buffer
	if code := run(t.Context(), []string{"healthcheck"}, strings.NewReader(""), &bytes.Buffer{}, &errOut, env); code != 0 {
		t.Errorf("healthcheck against a running server = %d: %s", code, errOut.String())
	}
	// Nothing listens on port 1.
	errOut.Reset()
	if code := run(t.Context(), []string{"healthcheck"}, strings.NewReader(""), &bytes.Buffer{}, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_LISTEN": "127.0.0.1:1"}[k]
	}); code != 1 || !strings.Contains(errOut.String(), "healthcheck:") {
		t.Errorf("healthcheck without a server = %d %q, want 1", code, errOut.String())
	}
}

func TestLivezURL(t *testing.T) {
	for listen, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/livez",
		"0.0.0.0:8080":   "http://127.0.0.1:8080/livez",
		"[::]:9000":      "http://[::1]:9000/livez",
		"10.1.2.3:8080":  "http://10.1.2.3:8080/livez",
		"localhost:8080": "http://localhost:8080/livez",
	} {
		if got, err := livezURL(listen); err != nil || got != want {
			t.Errorf("livezURL(%q) = %q, %v; want %q", listen, got, err, want)
		}
	}
	if _, err := livezURL("8080"); err == nil {
		t.Error("livezURL(8080) error = nil")
	}
}

func TestDoctorCLI(t *testing.T) {
	data := testData(t) // created by token create: 0700, owned by the test user
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"doctor"}, strings.NewReader(""), &out, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_DATA": data, "MCPORTAL_CHILD_UID": "4242", "MCPORTAL_CHILD_GID": "4242"}[k]
	})
	got := out.String()
	if !strings.HasPrefix(got, "mcportal ") || !strings.Contains(got, "ok    data directory: "+data+" is private") {
		t.Errorf("doctor output:\n%s", got)
	}
	// Only the capabilities decide: a test user without SETUID fails,
	// root (as in CI's container test) passes.
	if code != 0 && !strings.Contains(got, "FAIL  child separation: MCPortal lacks the capabilities") {
		t.Errorf("doctor = %d, output:\n%s", code, got)
	}
	if code := run(t.Context(), []string{"doctor", "extra"}, strings.NewReader(""), &out, &errOut, func(string) string { return "" }); code != 2 {
		t.Errorf("doctor extra = %d, want 2", code)
	}
	if code := run(t.Context(), []string{"doctor"}, strings.NewReader(""), &out, &errOut, func(k string) string {
		return map[string]string{"MCPORTAL_DOCKER_URL": "tcp://x"}[k]
	}); code != 2 {
		t.Errorf("doctor with a bad setting = %d, want 2", code)
	}
}
