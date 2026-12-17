package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

func TestSecretEnv(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("  from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		name    string
		env     map[string]string
		want    string
		wantErr string
	}{
		{name: "variable", env: map[string]string{"TOKEN": "plain"}, want: "plain"},
		{name: "file wins and is trimmed", env: map[string]string{"TOKEN": "plain", "TOKEN_FILE": file}, want: "from-file"},
		{name: "missing file", env: map[string]string{"TOKEN_FILE": file + ".missing"}, wantErr: "TOKEN_FILE"},
		{name: "unset", env: map[string]string{}, wantErr: "TOKEN (or TOKEN_FILE) is not set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := secretEnv(env(tc.env), "TOKEN")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("secretEnv() error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("secretEnv() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "[::1]:8080": true, "127.1.2.3:1": true,
		"10.0.0.5:8080": false, "[2001:db8::1]:80": false, "0.0.0.0:80": false,
	} {
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := isLoopback(tcp); got != want {
			t.Errorf("isLoopback(%s) = %v, want %v", addr, got, want)
		}
	}
	if isLoopback(&net.UnixAddr{Name: "/run/x.sock", Net: "unix"}) {
		t.Error("isLoopback(unix socket) = true, want false")
	}
}

func TestReceiverNames(t *testing.T) {
	if got := receiverNames(nil); got != "" {
		t.Errorf("receiverNames(nil) = %q, want empty", got)
	}
	rs := []events.Receiver{{Name: "wake"}, {Name: "chat"}}
	if got := receiverNames(rs); got != "wake, chat" {
		t.Errorf("receiverNames() = %q, want %q", got, "wake, chat")
	}
}

func TestPortalEventsCountResults(t *testing.T) {
	p := &portalEvents{down: map[string]bool{}}
	p.onResult("wake", "delivered") // before attach: counted once attached
	m := newPortalMetrics("test", supervisor.New(supervisor.Options{}))
	p.attach(m.reg)
	p.onResult("wake", "delivered")
	p.onResult("wake", "delivered")
	p.onResult("wake", "failed")
	var buf bytes.Buffer
	if _, err := m.reg.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`mcportal_event_deliveries_total{receiver="wake",outcome="delivered"} 3`,
		`mcportal_event_deliveries_total{receiver="wake",outcome="failed"} 1`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, buf.String())
		}
	}
}

func TestPortalMetricsOnCall(t *testing.T) {
	m := newPortalMetrics("v9.9.9", supervisor.New(supervisor.Options{}))
	m.onCall(hub.CallEvent{Server: "mail", Tool: "send", Outcome: "ok", Duration: 40 * time.Millisecond})
	m.onCall(hub.CallEvent{Server: "mail", Tool: "send", Outcome: "denied", Duration: time.Millisecond})
	var buf bytes.Buffer
	if _, err := m.reg.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`mcportal_tool_calls_total{server="mail",tool="send",outcome="ok"} 1`,
		`mcportal_tool_calls_total{server="mail",tool="send",outcome="denied"} 1`,
		`mcportal_tool_call_duration_seconds_count{server="mail"} 2`,
		`mcportal_build_info{version="v9.9.9"} 1`,
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, buf.String())
		}
	}
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestLogOperator(t *testing.T) {
	key, err := auth.ParseSecretKey(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		setup func(*store.Store)
		key   *auth.SecretKey
		want  string
	}{
		{name: "no password", setup: func(*store.Store) {}, want: "password page off"},
		{name: "password", setup: func(db *store.Store) { _ = db.SetPassword(t.Context(), "hash", "test") }, want: "password page on"},
		{name: "TOTP without key", setup: func(db *store.Store) {
			_ = db.SetPassword(t.Context(), "hash", "test")
			_ = db.SetTOTP(t.Context(), "sealed", 1, "test")
		}, want: "TOTP is enabled but MCPORTAL_SECRET_KEY is not set"},
		{name: "TOTP with key", setup: func(db *store.Store) {
			_ = db.SetPassword(t.Context(), "hash", "test")
			_ = db.SetTOTP(t.Context(), "sealed", 1, "test")
		}, key: key, want: "password page on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestStore(t)
			tc.setup(db)
			var buf bytes.Buffer
			logOperator(t.Context(), slog.New(slog.NewTextHandler(&buf, nil)), db, tc.key)
			if !strings.Contains(buf.String(), tc.want) {
				t.Errorf("logOperator() logged %q, want it to contain %q", buf.String(), tc.want)
			}
		})
	}
}

func TestUnlockPageLinks(t *testing.T) {
	db := openTestStore(t)
	link := unlockPage(db, "https://portal.example")
	if got := link(t.Context(), "r1"); got != "" {
		t.Errorf("link without an operator password = %q, want none: the page is off", got)
	}
	if err := db.SetPassword(t.Context(), "hash", "test"); err != nil {
		t.Fatal(err)
	}
	if got := link(t.Context(), "r1"); got != "https://portal.example/unlock/r/r1" {
		t.Errorf("link = %q, want the request page", got)
	}
	if got := unlockPage(db, "")(t.Context(), "r1"); got != "" {
		t.Errorf("link without MCPORTAL_PUBLIC_URL = %q, want none", got)
	}
}

// The link a bot gets does not carry the user info of MCPORTAL_PUBLIC_URL,
// also not a password with an unencoded / ? # or @.
func TestUnlockPageLinkHasNoUserInfo(t *testing.T) {
	db := openTestStore(t)
	if err := db.SetPassword(t.Context(), "hash", "test"); err != nil {
		t.Fatal(err)
	}
	for _, publicURL := range []string{
		"https://svcacct:s3cret@portal.example",
		"https://svcacct:s3/cret@portal.example",
		"https://svcacct:s3?cret@portal.example",
		"https://svcacct:s3#cret@portal.example",
		"https://svcacct:1/s3cret@portal.example",
	} {
		if got := unlockPage(db, publicURL)(t.Context(), "r1"); got != "https://portal.example/unlock/r/r1" {
			t.Errorf("link for %q = %q, want the request page without user info", publicURL, got)
		}
	}
}

func TestLineReaderWithoutTerminal(t *testing.T) {
	lr := newLineReader(strings.NewReader("first\r\nsecond\n"), io.Discard)
	for _, want := range []string{"first", "second"} {
		if got, err := lr.read("> ", true); err != nil || got != want {
			t.Errorf("read() = %q, %v; want %q", got, err, want)
		}
	}
	if _, err := lr.read("> ", false); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("read() at the end = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestHealthEndpointDetailsNeedAToken(t *testing.T) {
	_, base, _ := startServe(t, writeConfig(t, `{"mcpServers": {"alpha": {"command": "x"}, "broken": {"type": "sse", "url": "http://x"}}}`))
	if code, body := get(t, base+"/health", ""); code != 200 || strings.TrimSpace(body) != `{"status":"ok"}` {
		t.Errorf("GET /health without a token = %d %q, want only the status", code, body)
	}
	if code, _ := get(t, base+"/health", "Bearer not-a-token"); code != http.StatusUnauthorized {
		t.Errorf("GET /health with a bad token = %d, want 401", code)
	}
	code, body := get(t, base+"/health", "Bearer "+botToken(t))
	if code != 200 {
		t.Fatalf("GET /health with a token = %d %q, want 200", code, body)
	}
	var got struct {
		Status  string
		Version string
		Servers []struct{ Name, Status, Error string }
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != "ok" || got.Version != version || len(got.Servers) != 2 {
		t.Fatalf("GET /health = %+v, want ok, the version and two servers", got)
	}
	for _, s := range got.Servers {
		if s.Name == "broken" && s.Error == "" {
			t.Errorf("server %q has no error in /health, want its config error", s.Name)
		}
		if s.Name == "alpha" && s.Error != "" {
			t.Errorf("server %q error = %q, want none", s.Name, s.Error)
		}
	}
}
