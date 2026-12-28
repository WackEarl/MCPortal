package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

const eventsSecret = "events-secret-0123456789"

type delivered struct {
	typ  string
	data map[string]any
}

// eventSink is a receiver that checks the signature of every delivery.
type eventSink struct {
	srv *httptest.Server
	ch  chan delivered
}

func newEventSink(t *testing.T) *eventSink {
	t.Helper()
	s := &eventSink{ch: make(chan delivered, 32)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !approk.Verify(eventsSecret, r.Header.Get(events.HeaderSignature), body, time.Now()) {
			t.Errorf("delivery has an invalid signature %q", r.Header.Get(events.HeaderSignature))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var ev struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(body, &ev); err != nil || ev.Type != r.Header.Get(events.HeaderEvent) {
			t.Errorf("delivery body %q does not match the event header: %v", body, err)
		}
		s.ch <- delivered{ev.Type, ev.Data}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *eventSink) next(t *testing.T, typ string) map[string]any {
	t.Helper()
	select {
	case d := <-s.ch:
		if d.typ != typ {
			t.Fatalf("next event = %q %v, want %q", d.typ, d.data, typ)
		}
		return d.data
	case <-time.After(10 * time.Second):
		t.Fatalf("no %q event within 10 s", typ)
	}
	return nil
}

func (s *eventSink) none(t *testing.T) {
	t.Helper()
	select {
	case d := <-s.ch:
		t.Fatalf("unexpected event %q %v", d.typ, d.data)
	case <-time.After(300 * time.Millisecond):
	}
}

func eventsConfig(t *testing.T, url string, types ...string) string {
	t.Helper()
	exe, args := fakemcp.StdioCommand()
	cfg, _ := json.Marshal(map[string]any{
		"mcpServers": map[string]any{"s": map[string]any{"command": exe, "args": args, "env": fakemcp.StdioEnv()}},
		"events":     map[string]any{"ops": map[string]any{"url": url, "secret": eventsSecret, "events": types, "retries": 0}},
	})
	return string(cfg)
}

func callTool(t *testing.T, cs *mcp.ClientSession, tool string) {
	t.Helper()
	// A crash ends the connection mid-call; that error is expected.
	// The arguments must fit the tool's input schema: echo needs text, the others take none.
	args := map[string]any{}
	if tool == "echo" {
		args["text"] = "x"
	}
	_, _ = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": "s", "tool": tool, "arguments": args}})
}

// A server that crashes and comes back produces signed server_down and
// server_up events through the real serve process, and an event type that is
// not subscribed produces nothing.
func TestServerDownAndUpEventsThroughServe(t *testing.T) {
	sink := newEventSink(t)
	_, base, _ := startServe(t, writeConfig(t, eventsConfig(t, sink.srv.URL, events.ServerDown, events.ServerUp)),
		"MCPORTAL_METRICS_TOKEN="+testMetricsToken)
	cs := connectHub(t, base)

	callTool(t, cs, "echo") // waking an on-demand server is not a recovery
	sink.none(t)

	callTool(t, cs, "crash")
	data := sink.next(t, events.ServerDown)
	if data["server"] != "s" || data["status"] != "down" {
		t.Errorf("server_down data = %v, want server s and status down", data)
	}
	callTool(t, cs, "echo")
	data = sink.next(t, events.ServerUp)
	if data["server"] != "s" || data["status"] != "up" || data["previous"] != "starting" {
		t.Errorf("server_up data = %v, want server s, status up, previous starting", data)
	}
	_, body := get(t, base+"/metrics", "Bearer "+testMetricsToken)
	want := `mcportal_event_deliveries_total{receiver="ops",outcome="delivered"} 2`
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(body, want) && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond) // the counter is bumped just after the response
		_, body = get(t, base+"/metrics", "Bearer "+testMetricsToken)
	}
	if !strings.Contains(body, want) {
		t.Errorf("/metrics lacks %q:\n%s", want, body)
	}
}

// The receivers follow the config file without a restart.
func TestEventReceiversReload(t *testing.T) {
	sink := newEventSink(t)
	path := writeConfig(t, eventsConfig(t, sink.srv.URL, events.ServerDown))
	_, base, _ := startServe(t, path)
	cs := connectHub(t, base)

	callTool(t, cs, "crash")
	sink.next(t, events.ServerDown) // the old config sends server_down only
	if err := os.WriteFile(path, []byte(eventsConfig(t, sink.srv.URL, events.ServerUp)), 0o600); err != nil {
		t.Fatal(err)
	}
	// Until the reload took effect a recovery is not sent; afterwards only
	// server_up is, and server_down no longer is.
	for deadline := time.Now().Add(20 * time.Second); ; {
		callTool(t, cs, "echo")
		select {
		case d := <-sink.ch:
			if d.typ == events.ServerDown {
				continue // from the crash above, still sent by the old config
			}
			if d.typ != events.ServerUp {
				t.Fatalf("event %q after the reload, want server_up", d.typ)
			}
		case <-time.After(1500 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("the reload did not subscribe server_up")
			}
			callTool(t, cs, "crash")
			continue
		}
		break
	}
	// Drain what the old config may still have queued, then crash again.
	time.Sleep(300 * time.Millisecond)
	for len(sink.ch) > 0 {
		<-sink.ch
	}
	callTool(t, cs, "crash")
	sink.none(t)
}

// What the store reports about grants becomes signed events with only the
// documented fields.
func TestGrantEvents(t *testing.T) {
	sink := newEventSink(t)
	ctx := t.Context()
	clk := clock.NewFake(time.Unix(1_700_000_000, 0))
	db, err := store.Open(ctx, t.TempDir(), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	pe := newPortalEvents(ctx, nil, "test")
	t.Cleanup(func() { pe.close(ctx, eventsCloseTimeout) })
	pe.setReceivers([]events.Receiver{{Name: "ops", URL: sink.srv.URL, Secret: eventsSecret, Timeout: time.Second}})
	db.SetGrantObserver(pe.onGrant)

	if _, err := db.GrantWindow(ctx, "g1", "bot", "srv", "send", 10*time.Minute, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	data := sink.next(t, events.UnlockGranted)
	if data["bot"] != "bot" || data["server"] != "srv" || data["kind"] != "window" || data["tool"] != "send" || data["via"] != "cli" || data["expires_at"] == nil {
		t.Errorf("unlock_granted data = %v", data)
	}
	if _, err := db.RevokeGrants(ctx, "bot", "srv", "op"); err != nil {
		t.Fatal(err)
	}
	data = sink.next(t, events.UnlockRevoked)
	if data["bot"] != "bot" || data["server"] != "srv" || data["tool"] != "send" || data["revoked_by"] != "op" {
		t.Errorf("unlock_revoked data = %v", data)
	}
	if _, err := db.GrantWindow(ctx, "g2", "bot", "srv", "send", time.Minute, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	sink.next(t, events.UnlockGranted)
	clk.Advance(2 * time.Minute)
	if _, err := db.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	data = sink.next(t, events.UnlockExpired)
	if data["bot"] != "bot" || data["server"] != "srv" || data["tool"] != "send" {
		t.Errorf("unlock_expired data = %v", data)
	}
	for k := range data {
		if strings.Contains(k, "hash") || strings.Contains(k, "secret") {
			t.Errorf("unlock_expired data has the field %q", k)
		}
	}
	sink.none(t)
}

// Each bot's receiver gets only its own unlocks, also after a reload that
// swaps the filters; server events never reach a receiver that filters on a
// bot. The receivers come from a real config file, so the wiring from
// mcp.json to the filter is covered.
func TestBotFilteredUnlockEvents(t *testing.T) {
	alphaSink, betaSink := newEventSink(t), newEventSink(t)
	receivers := func(alphaBot, betaBot string) []events.Receiver {
		t.Helper()
		js, err := json.Marshal(map[string]any{
			"mcpServers": map[string]any{"srv": map[string]any{"command": "x"}},
			"events": map[string]any{
				"alpha": map[string]any{"url": alphaSink.srv.URL, "secret": eventsSecret, "bots": []string{alphaBot}, "retries": 0},
				"beta":  map[string]any{"url": betaSink.srv.URL, "secret": eventsSecret, "bots": []string{betaBot}, "servers": []string{"srv"}, "retries": 0},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse(js, func(string) (string, bool) { return "", false })
		if err != nil || len(cfg.Events) != 2 {
			t.Fatalf("Parse() = %d receivers, %v (warnings %q), want 2", len(cfg.Events), err, cfg.Warnings)
		}
		return cfg.Events
	}

	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir(), clock.NewFake(time.Unix(1_700_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	pe := newPortalEvents(ctx, nil, "test")
	t.Cleanup(func() { pe.close(ctx, eventsCloseTimeout) })
	pe.setReceivers(receivers("alpha", "beta"))
	db.SetGrantObserver(pe.onGrant)

	grant := func(id, bot string) {
		t.Helper()
		if _, err := db.GrantWindow(ctx, id, bot, "srv", "send", 10*time.Minute, "approk", "op"); err != nil {
			t.Fatal(err)
		}
	}
	grant("g1", "alpha")
	if d := alphaSink.next(t, events.UnlockGranted); d["bot"] != "alpha" || d["via"] != "approk" {
		t.Errorf("alpha got %v, want its own unlock via approk", d)
	}
	betaSink.none(t)

	grant("g2", "beta")
	if d := betaSink.next(t, events.UnlockGranted); d["bot"] != "beta" {
		t.Errorf("beta got %v, want its own unlock", d)
	}
	alphaSink.none(t)

	pe.onStatus("srv", supervisor.StatusUp, supervisor.StatusDown) // a server event has no bot
	alphaSink.none(t)
	betaSink.none(t)

	// Reload with swapped filters: the receivers follow without a restart.
	pe.setReceivers(receivers("beta", "alpha"))
	grant("g3", "alpha")
	if d := betaSink.next(t, events.UnlockGranted); d["bot"] != "alpha" {
		t.Errorf("after the reload the receiver beta got %v, want the unlock of alpha", d)
	}
	alphaSink.none(t)
}

// A receiver with fixed headers (a webhook that wants "Authorization: Bearer
// <key>") gets them from the config file, with ${VAR} expanded, together with
// the signature.
func TestEventReceiverFixedHeadersThroughConfig(t *testing.T) {
	type seen struct{ auth, custom, sig string }
	got := make(chan seen, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !approk.Verify(eventsSecret, r.Header.Get(events.HeaderSignature), body, time.Now()) {
			t.Errorf("delivery has an invalid signature %q", r.Header.Get(events.HeaderSignature))
		}
		got <- seen{r.Header.Get("Authorization"), r.Header.Get("X-Api-Version"), r.Header.Get(events.HeaderSignature)}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	js, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{"srv": map[string]any{"command": "x"}},
		"events": map[string]any{"homey": map[string]any{
			"url": srv.URL, "secret": eventsSecret, "events": []string{"unlock_granted"}, "bots": []string{"homey"}, "retries": 0,
			"headers": map[string]string{"Authorization": "Bearer ${HOMEY_WEBHOOK_KEY}", "X-Api-Version": "2"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(js, func(k string) (string, bool) { return "key-from-env", k == "HOMEY_WEBHOOK_KEY" })
	if err != nil || len(cfg.Events) != 1 {
		t.Fatalf("Parse() = %d receivers, %v (warnings %q), want 1", len(cfg.Events), err, cfg.Warnings)
	}

	ctx := t.Context()
	db, err := store.Open(ctx, t.TempDir(), clock.NewFake(time.Unix(1_700_000_000, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	pe := newPortalEvents(ctx, nil, "test")
	t.Cleanup(func() { pe.close(ctx, eventsCloseTimeout) })
	pe.setReceivers(cfg.Events)
	db.SetGrantObserver(pe.onGrant)

	if _, err := db.GrantWindow(ctx, "g1", "homey", "srv", "send", 10*time.Minute, "approk", "op"); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-got:
		if s.auth != "Bearer key-from-env" || s.custom != "2" || s.sig == "" {
			t.Errorf("headers = %+v, want the fixed headers and the signature", s)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery within 10 s")
	}
}
