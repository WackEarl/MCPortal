package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// listCLI has an open request of alpha for tools on "mail", made while the
// limits were the defaults, and runs the CLI with the given unlock settings.
func listCLI(t *testing.T, settings string, tools []string) (id string, cli func(args ...string) (int, string, string)) {
	t.Helper()
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": `+settings+`}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := unlock.New(unlock.Options{Store: db, Limits: func(string) (int, bool) { return 30, true }})
	st, err := svc.RequestUnlock(t.Context(), unlock.Ask{Bot: "alpha", Server: "mail", Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	return st.Request.ID, func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
}

func TestMultiToolCLIShowsEveryName(t *testing.T) {
	names := make([]string, 8)
	for i := range names {
		names[i] = fmt.Sprintf("tool_%d_", i) + strings.Repeat("x", 121)
	}
	id, cli := listCLI(t, `{}`, names)
	all := strings.Join(names, ", ")
	for _, args := range [][]string{{"unlock", "list"}, {"unlock", "show", id}} {
		if code, out, errOut := cli(args...); code != 0 || !strings.Contains(out, all) {
			t.Errorf("%v = %d, %s%s, want all eight names", args, code, out, errOut)
		}
	}
	if code, out, errOut := cli("unlock", "grant", id); code != 0 || !strings.HasPrefix(out, "granted") {
		t.Fatalf("unlock grant = %d, %s%s", code, out, errOut)
	}
	_, out, _ := cli("unlock", "list")
	if n := strings.Count(out, " window "); n != 8 {
		t.Errorf("%d windows after the grant, want 8:\n%s", n, out)
	}
	if _, out, _ := cli("audit"); !strings.Contains(out, "tools="+all) {
		t.Errorf("the audit does not name the list:\n%s", out)
	}
}

// The CLI checks the list against the config like the server does.
func TestMultiToolCLIFollowsTheSettings(t *testing.T) {
	for settings, want := range map[string]string{
		`{"maxTools": 1}`:  "allows only 1",
		`{"tools": ["a"]}`: `tool "b" of server "mail" is not locked any more`,
	} {
		id, cli := listCLI(t, settings, []string{"a", "b"})
		if code, out, errOut := cli("unlock", "grant", id); code == 0 || !strings.Contains(errOut, want) || strings.Contains(out, "granted") {
			t.Errorf("%s: unlock grant = %d, %s%s, want a refusal with %q", settings, code, out, errOut, want)
		}
		if _, out, _ := cli("unlock", "show", id); !strings.Contains(out, "state:   expired") {
			t.Errorf("%s: request after the refusal:\n%s\nwant it expired", settings, out)
		}
	}
}

// serve reads the limit that the CLI reads.
func TestMultiToolLimitOfServe(t *testing.T) {
	src := &statusCounter{infos: map[string]supervisor.Info{
		"default": {Config: &config.Server{Unlock: &config.Unlock{}}},
		"three":   {Config: &config.Server{Unlock: &config.Unlock{MaxTools: 3}}},
		"open":    {Config: &config.Server{}},
		"broken":  {Config: &config.Server{Error: "x", Unlock: &config.Unlock{MaxTools: 3}}},
	}}
	for server, want := range map[string]int{"default": 8, "three": 3, "open": 0, "broken": 0, "missing": 0} {
		if got := maxToolsOf(src)(server); got != want {
			t.Errorf("maxToolsOf(%s) = %d, want %d", server, got, want)
		}
	}
}

func TestMultiToolEvents(t *testing.T) {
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
	if _, _, err := db.CreateRequest(ctx, store.UnlockRequest{ID: "r1", Code: "ABC234", Bot: "bot", Server: "srv", Tools: []string{"a", "b"}, Minutes: 5, ExpiresAt: clk.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Decide(ctx, store.Decision{RequestID: "r1", Grant: true, Duration: 5 * time.Minute, Via: "approk"}); err != nil {
		t.Fatal(err)
	}
	check := func(typ string) {
		t.Helper()
		data := sink.next(t, typ)
		if _, single := data["tool"]; single || !slices.Equal(data["tools"].([]any), []any{"a", "b"}) {
			t.Errorf("%s data = %v, want tools instead of tool", typ, data)
		}
	}
	check(events.UnlockGranted)
	clk.Advance(6 * time.Minute)
	if _, err := db.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	check(events.UnlockExpired)
	sink.none(t)
}
