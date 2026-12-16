package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/secretscan"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// Put together here, so that no secret scanner of a repository host takes the
// test file for a leak.
var testGitHubToken = "gh" + "p_" + strings.Repeat("a1", 18)

type auditSpy struct {
	mu      sync.Mutex
	entries []store.AuditEntry
	err     error
}

func (a *auditSpy) write(_ context.Context, e store.AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return a.err
}

func (a *auditSpy) list() []store.AuditEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]store.AuditEntry(nil), a.entries...)
}

type emitSpy struct {
	mu  sync.Mutex
	got []map[string]any
}

func (e *emitSpy) emit(typ string, data map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	data["type"] = typ
	e.got = append(e.got, data)
}

func (e *emitSpy) list() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]map[string]any(nil), e.got...)
}

func secretEvent(block bool, dir string, n int) hub.SecretEvent {
	f := make([]secretscan.Finding, n)
	for i := range f {
		f[i] = secretscan.Finding{Kind: "github-token", Path: "arguments.text", Offset: i}
	}
	return hub.SecretEvent{Bot: "alpha", Server: "mail", Tool: "send", Direction: dir, Block: block, Count: n, Findings: f}
}

func TestSecretWatchWritesAuditEntryAndEvent(t *testing.T) {
	a, e := &auditSpy{}, &emitSpy{}
	w := newSecretWatch(slog.New(slog.DiscardHandler), a.write, e.emit)
	var counted []string
	w.count = func(server, direction, action string) { counted = append(counted, server+"/"+direction+"/"+action) }

	w.onSecret(t.Context(), secretEvent(true, hub.DirectionArguments, 2))
	entries := a.list()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %v, want 1", entries)
	}
	got := entries[0]
	want := store.AuditEntry{Actor: "alpha", Event: "secret_blocked", Bot: "alpha", Server: "mail", Tool: "send",
		Detail: "direction=arguments action=block findings=2 at=github-token@arguments.text:0,github-token@arguments.text:1"}
	if got != want {
		t.Errorf("audit entry = %+v, want %+v", got, want)
	}
	evs := e.list()
	if len(evs) != 1 || evs[0]["type"] != events.SecretDetected || evs[0]["action"] != "block" || evs[0]["count"] != 2 ||
		evs[0]["bot"] != "alpha" || evs[0]["server"] != "mail" || evs[0]["tool"] != "send" || evs[0]["direction"] != "arguments" {
		t.Errorf("events = %v", evs)
	}
	if fs, _ := evs[0]["findings"].([]map[string]any); len(fs) != 2 || fs[0]["kind"] != "github-token" || fs[0]["path"] != "arguments.text" {
		t.Errorf("event findings = %v", evs[0]["findings"])
	}
	if len(counted) != 1 || counted[0] != "mail/arguments/block" {
		t.Errorf("counted = %v", counted)
	}

	// A warning is another audit event.
	w.onSecret(t.Context(), secretEvent(false, hub.DirectionResult, 1))
	if es := a.list(); len(es) != 2 || es[1].Event != "secret_warned" || !strings.HasPrefix(es[1].Detail, "direction=result action=warn findings=1") {
		t.Errorf("audit entries = %+v", es)
	}
}

// The same bot, server, tool, direction and action get one entry a minute; what
// is held back is counted in the next one and in the metric.
func TestSecretWatchThrottlesAndCountsWhatItHoldsBack(t *testing.T) {
	a, e := &auditSpy{}, &emitSpy{}
	w := newSecretWatch(slog.New(slog.DiscardHandler), a.write, e.emit)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	counted := 0
	w.count = func(string, string, string) { counted++ }

	for range 5 {
		w.onSecret(t.Context(), secretEvent(false, hub.DirectionArguments, 1))
		now = now.Add(5 * time.Second)
	}
	if n := len(a.list()); n != 1 || len(e.list()) != 1 {
		t.Fatalf("entries = %d, events = %d, want 1 each", n, len(e.list()))
	}
	if counted != 5 {
		t.Errorf("counted = %d, want 5: the metric counts every call", counted)
	}
	// Another direction, action, tool or bot is not held back.
	w.onSecret(t.Context(), secretEvent(false, hub.DirectionResult, 1))
	w.onSecret(t.Context(), secretEvent(true, hub.DirectionArguments, 1))
	other := secretEvent(false, hub.DirectionArguments, 1)
	other.Bot = "beta"
	w.onSecret(t.Context(), other)
	if n := len(a.list()); n != 4 {
		t.Fatalf("entries = %d, want 4", n)
	}
	now = now.Add(time.Minute)
	w.onSecret(t.Context(), secretEvent(false, hub.DirectionArguments, 1))
	es := a.list()
	if last := es[len(es)-1]; !strings.HasSuffix(last.Detail, " held_back=4") {
		t.Errorf("detail = %q, want it to say 4 were held back", last.Detail)
	}
	if evs := e.list(); evs[len(evs)-1]["suppressed"] != 4 {
		t.Errorf("event suppressed = %v, want 4", evs[len(evs)-1]["suppressed"])
	}
}

func TestSecretWatchMemoryIsBounded(t *testing.T) {
	a, e := &auditSpy{}, &emitSpy{}
	w := newSecretWatch(slog.New(slog.DiscardHandler), a.write, e.emit)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return now }
	for i := range maxSecretKeys + 100 {
		ev := secretEvent(false, hub.DirectionArguments, 1)
		ev.Bot = "bot" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		w.onSecret(t.Context(), ev)
	}
	if len(w.last) > maxSecretKeys {
		t.Errorf("%d keys remembered, want at most %d", len(w.last), maxSecretKeys)
	}
	// When the table is full of recent entries a finding is still reported.
	if got := len(a.list()); got != maxSecretKeys+100 {
		t.Errorf("entries = %d, want every distinct one reported (%d)", got, maxSecretKeys+100)
	}
	// Old entries make room again.
	now = now.Add(2 * time.Minute)
	w.onSecret(t.Context(), secretEvent(false, hub.DirectionArguments, 1))
	if len(w.last) >= maxSecretKeys {
		t.Errorf("%d keys remembered after the old ones expired", len(w.last))
	}
}

// A failing audit write does not stop anything and does not hide the event.
func TestSecretWatchAuditFailureIsLoggedNotFatal(t *testing.T) {
	a, e := &auditSpy{err: errors.New("disk full")}, &emitSpy{}
	var logs strings.Builder
	w := newSecretWatch(slog.New(slog.NewTextHandler(&logs, nil)), a.write, e.emit)
	w.onSecret(t.Context(), secretEvent(true, hub.DirectionArguments, 1))
	if len(e.list()) != 1 {
		t.Error("the event was not emitted")
	}
	if !strings.Contains(logs.String(), "writing the audit log failed") || !strings.Contains(logs.String(), "disk full") {
		t.Errorf("log = %q, want the failure", logs.String())
	}
}

func TestSecretDetailIsBounded(t *testing.T) {
	d := secretDetail(secretEvent(false, hub.DirectionResult, secretscan.MaxFindings), 0)
	if n := strings.Count(d, "github-token@"); n != maxAuditFindings {
		t.Errorf("detail lists %d positions, want %d", n, maxAuditFindings)
	}
	if !strings.Contains(d, "findings=50") {
		t.Errorf("detail = %q, want the full count", d)
	}
}

// Through the real serve process: config, scan, refusal, audit entry, signed
// event and metric, and nothing of the value anywhere.
func TestSecretScanThroughServe(t *testing.T) {
	sink := newEventSink(t)
	exe, args := fakemcp.StdioCommand()
	cfg, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"s": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv(),
				"secretScan": map[string]any{"arguments": "block", "results": "warn"}},
			"w": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv(), "secretScan": true},
		},
		"events": map[string]any{"ops": map[string]any{"url": sink.srv.URL, "secret": eventsSecret, "events": []string{events.SecretDetected}, "retries": 0}},
	})
	cfgPath := writeConfig(t, string(cfg))
	_, base, _ := startServe(t, cfgPath, "MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	cs := connectHub(t, base)
	call := func(server, text string) *mcp.CallToolResult {
		t.Helper()
		return hubCall(t, cs, "call_tool", map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": text}})
	}

	// Clean: nothing happens.
	if res := call("s", "hello"); res.IsError || resultText(res) != "hello" {
		t.Fatalf("clean call = %q (error %v)", resultText(res), res.IsError)
	}
	sink.none(t)

	// Blocked arguments.
	res := call("s", "key "+testGitHubToken)
	if !res.IsError || !strings.Contains(resultText(res), "secret_detected") {
		t.Fatalf("call with a secret = %q (error %v), want secret_detected", resultText(res), res.IsError)
	}
	if strings.Contains(resultText(res), testGitHubToken) {
		t.Errorf("the answer repeats the secret: %q", resultText(res))
	}
	data := sink.next(t, events.SecretDetected)
	if data["server"] != "s" || data["tool"] != "echo" || data["direction"] != "arguments" || data["action"] != "block" || data["bot"] != "test-bot" {
		t.Errorf("event data = %v", data)
	}
	if b, _ := json.Marshal(data); strings.Contains(string(b), testGitHubToken[:12]) {
		t.Errorf("event carries the secret: %s", b)
	}
	// The second one within the minute is held back.
	call("s", "again "+testGitHubToken)
	sink.none(t)

	// A warning passes the call (the echo comes back, so the result is found as well).
	if res := call("w", "key "+testGitHubToken); res.IsError {
		t.Fatalf("warning server refused the call: %s", resultText(res))
	}
	for _, dir := range []string{"arguments", "result"} {
		data := sink.next(t, events.SecretDetected)
		if data["server"] != "w" || data["action"] != "warn" || data["direction"] != dir {
			t.Errorf("event %q data = %v", dir, data)
		}
	}

	// The audit log has the entries, with positions and without the value.
	db, err := store.Open(t.Context(), testData(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	entries, err := db.ListAudit(t.Context(), 20, "test-bot")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Event, "secret_") {
			continue // token_created of the test bot
		}
		names = append(names, e.Event+"/"+e.Server)
		if strings.Contains(e.Detail, testGitHubToken[:12]) {
			t.Errorf("audit entry %q carries the secret: %q", e.Event, e.Detail)
		}
	}
	slices.Sort(names)
	if want := "secret_blocked/s secret_warned/w secret_warned/w"; strings.Join(names, " ") != want {
		t.Errorf("audit events = %v, want %s", names, want)
	}
	for _, e := range entries {
		if e.Event == "secret_blocked" && !strings.Contains(e.Detail, "github-token@arguments.text:4") {
			t.Errorf("blocked entry detail = %q, want the kind and position", e.Detail)
		}
	}

	_, body := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	for _, want := range []string{
		`mcportal_secret_findings_total{server="s",direction="arguments",action="block"} 2`,
		`mcportal_secret_findings_total{server="w",direction="arguments",action="warn"} 1`,
		`mcportal_secret_findings_total{server="w",direction="result",action="warn"} 1`,
		`mcportal_tool_calls_total{server="s",tool="echo",outcome="secret_detected"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	if strings.Contains(body, testGitHubToken[:12]) {
		t.Error("/metrics carries the secret")
	}
}
