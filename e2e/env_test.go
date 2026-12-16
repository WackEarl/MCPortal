// Package e2e holds the end-to-end tests of approk and MCPortal. They run
// against a stack that the workflow has started (compose.yaml, scripts/up.sh)
// and talk to it over HTTP like a bot, an approver and a browser would. See
// README.md.
package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stack is where the system under test is and where the evidence goes.
type stackEnv struct {
	// approk, mcportal and dummy are base URLs without a trailing slash: the
	// ports that compose.yaml publishes.
	approk, mcportal, dummy string
	// secrets is the directory that scripts/prepare.sh filled.
	secrets string
	// artifacts is where screenshots, traces and the report are written.
	artifacts string
	// fast skips the scenarios that wait for the ten minutes of an unlock
	// request (expiry) or for the cooldown of a denial.
	fast bool
	// strictKnown makes a known issue fail the run instead of being reported.
	strictKnown bool
}

var stack stackEnv

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

func TestMain(m *testing.M) {
	stack = stackEnv{
		approk:      envOr("E2E_APPROK_URL", "http://127.0.0.1:8081"),
		mcportal:    envOr("E2E_MCPORTAL_URL", "http://127.0.0.1:8080"),
		dummy:       envOr("E2E_DUMMY_URL", "http://127.0.0.1:8082"),
		secrets:     envOr("E2E_SECRETS", ""),
		artifacts:   envOr("E2E_ARTIFACTS", "artifacts"),
		fast:        os.Getenv("E2E_FAST") == "1",
		strictKnown: os.Getenv("E2E_STRICT_KNOWN") == "1",
	}
	if stack.secrets == "" {
		fmt.Fprintln(os.Stderr, "E2E_SECRETS is not set: point it at the directory that scripts/prepare.sh filled")
		os.Exit(2)
	}
	if abs, err := filepath.Abs(stack.artifacts); err == nil {
		stack.artifacts = abs
	}
	if err := os.MkdirAll(stack.artifacts, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for name, url := range map[string]string{"approk": stack.approk + "/readyz", "mcportal": stack.mcportal + "/readyz", "dummy": stack.dummy + "/ctl/stats"} {
		if err := waitHTTP(url, 60*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "%s is not up: %v\n", name, err)
			os.Exit(2)
		}
	}
	code := m.Run()
	writeKnownReport()
	os.Exit(code)
}

func waitHTTP(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	var last error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:gosec,noctx // the URL is the stack under test
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			last = err
		}
		time.Sleep(time.Second)
	}
	return last
}

// secret reads a file of the secrets directory (trailing line break removed).
// The value is never logged.
func secret(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stack.secrets, name))
	if err != nil {
		t.Fatalf("read secret %s: %v", name, err)
	}
	return strings.TrimRight(string(b), "\r\n")
}

// waitFor polls cond until it holds or the time is up.
func waitFor(t testing.TB, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
