package hub

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// seenRequest is what the upstream of a server with bot variables received.
type seenRequest struct {
	user, team, role string
	auth, tier       string
	botHeaders       []string
}

type recordingUpstream struct {
	mu   sync.Mutex
	seen []seenRequest
	url  string
}

func (r *recordingUpstream) requests() []seenRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seenRequest(nil), r.seen...)
}

func newRecordingUpstream(t *testing.T) *recordingUpstream {
	t.Helper()
	rec := &recordingUpstream{}
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		seen := seenRequest{user: q.Get("user"), team: q.Get("team"), role: q.Get("role"), auth: req.Header.Get("Authorization"), tier: req.Header.Get("X-Tier")}
		for k, v := range req.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-bot") || strings.HasPrefix(strings.ToLower(k), "x-test-bot") {
				seen.botHeaders = append(seen.botHeaders, k+"="+strings.Join(v, ","))
			}
		}
		rec.mu.Lock()
		rec.seen = append(rec.seen, seen)
		rec.mu.Unlock()
		inner.ServeHTTP(w, req)
	}))
	t.Cleanup(ts.Close)
	rec.url = ts.URL
	return rec
}

// varsHubEnv is a hub whose server "vikunja" has bot variables: the roles dev
// (team dev) and helper (team helfer) see it, the role none does not.
func varsHubEnv(t *testing.T, more ...map[string]any) (*env, *recordingUpstream) {
	t.Helper()
	rec := newRecordingUpstream(t)
	dir := t.TempDir()
	for bot, tok := range map[string]string{"gary": "tok-gary", "cody": "tok-cody", "hiwy": "tok-hiwy", "alpha": "tok-alpha"} {
		if err := os.WriteFile(filepath.Join(dir, "svc-"+bot+".token"), []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	extra := map[string]any{
		"@secrets": dir,
		"vikunja": map[string]any{
			"url":     rec.url + "/mcp?user=${bot.name}&team=${bot.label.team}&role=${bot.role}",
			"headers": map[string]any{"Authorization": "Bearer ${file:" + dir + "/svc-${bot.name}.token}", "X-Tier": "${bot.label.tier:-none}"},
		},
		"@top": map[string]any{
			"roles": map[string]any{
				"dev":    map[string]any{"servers": map[string]any{"allow": []string{"vikunja", "local"}}, "labels": map[string]any{"team": "dev"}},
				"helper": map[string]any{"servers": map[string]any{"allow": []string{"vikunja", "local"}}, "labels": map[string]any{"team": "helfer"}},
				"none":   map[string]any{"servers": map[string]any{"allow": []string{"local"}}, "labels": map[string]any{"team": "none"}},
			},
			"bots": map[string]any{
				"gary": map[string]any{"role": "dev"}, "cody": map[string]any{"role": "dev"},
				"hiwy": map[string]any{"role": "helper"}, "alpha": map[string]any{"role": "none"},
			},
		},
	}
	for _, m := range more {
		maps.Copy(extra, m)
	}
	e := newEnv(t, extra)
	return e, rec
}

func callVikunja(e *env) *mcp.CallToolResult {
	return e.call(ToolCallTool, map[string]any{"server": "vikunja", "tool": "echo", "arguments": map[string]any{"text": "hi"}})
}

// Each bot connects with its own values, and list_servers says that the
// server is per bot.
func TestBotVarsAtTheHub(t *testing.T) {
	e, rec := varsHubEnv(t)
	hiwy, gary := e.clientFor("hiwy"), e.clientFor("gary")

	if entry := serverEntryOf(t, hiwy, "vikunja"); !entry.PerBot || entry.Status != "sleeping" || entry.Error != "" {
		t.Errorf("list_servers entry before the first call = %+v, want perBot, sleeping, no error", entry)
	}
	if res := callVikunja(hiwy); res.IsError || text(res) != "hi" {
		t.Fatalf("hiwy: %q (error %v)", text(res), res.IsError)
	}
	if res := callVikunja(gary); res.IsError || text(res) != "hi" {
		t.Fatalf("gary: %q (error %v)", text(res), res.IsError)
	}
	want := map[string]seenRequest{
		"hiwy": {user: "hiwy", team: "helfer", role: "helper", auth: "Bearer tok-hiwy", tier: "none"},
		"gary": {user: "gary", team: "dev", role: "dev", auth: "Bearer tok-gary", tier: "none"},
	}
	found := map[string]bool{}
	for _, got := range rec.requests() {
		w, ok := want[got.user]
		if !ok {
			t.Errorf("the upstream saw user %q", got.user)
			continue
		}
		found[got.user] = true
		got.botHeaders = nil
		if got.team != w.team || got.role != w.role || got.auth != w.auth || got.tier != w.tier {
			t.Errorf("request of %s = %+v, want %+v", w.user, got, w)
		}
	}
	if len(found) != 2 {
		t.Errorf("the upstream was reached as %v, want hiwy and gary", found)
	}
	// The state is the state of the instance of the caller.
	if entry := serverEntryOf(t, hiwy, "vikunja"); entry.Status != "up" || entry.ToolCount == nil {
		t.Errorf("entry for hiwy = %+v, want up with tools", entry)
	}
	if entry := serverEntryOf(t, e.clientFor("cody"), "vikunja"); entry.Status != "sleeping" {
		t.Errorf("entry for cody, who has not called = %+v, want sleeping", entry)
	}
}

// Nothing that the request carries changes the values: not a header, the
// query, an argument, the metadata or the session.
func TestBotVarsCannotBeSetByTheRequest(t *testing.T) {
	e, rec := varsHubEnv(t)
	client := mcp.NewClient(&mcp.Implementation{Name: "gary", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url + "?bot=gary&role=admin&team=dev", MaxRetries: -1,
		HTTPClient: &http.Client{Transport: spoofTransport{bot: "hiwy"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name: ToolCallTool,
		Arguments: map[string]any{
			"server": "vikunja", "tool": "echo", "arguments": map[string]any{"text": "hi"},
			"bot": "gary", "role": "admin", "team": "dev",
		},
		Meta: mcp.Meta{"bot": "gary", "role": "admin", "team": "dev"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("call failed: %s", text(res))
	}
	got := rec.requests()
	if len(got) == 0 {
		t.Fatal("the upstream saw nothing")
	}
	for _, r := range got {
		if r.user != "hiwy" || r.team != "helfer" || r.role != "helper" || r.auth != "Bearer tok-hiwy" || r.tier != "none" {
			t.Errorf("the upstream saw %+v: only the values of hiwy from token and config may reach it", r)
		}
		if len(r.botHeaders) != 0 {
			t.Errorf("bot headers of the request reached the upstream: %v", r.botHeaders)
		}
	}
}

// spoofTransport authenticates as bot and adds headers that claim other values.
type spoofTransport struct{ bot string }

func (s spoofTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(botHeader, s.bot)
	for k, v := range map[string]string{"X-Bot": "gary", "X-Bot-Role": "admin", "X-Bot-Label-Team": "dev", "X-Role": "admin"} {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A bot whose role does not give the server gets no instance: the answer is the
// one of a server that does not exist, and the upstream is not reached.
func TestBotVarsCannotReachAServerTheRoleDoesNotGive(t *testing.T) {
	e, rec := varsHubEnv(t)
	alpha := e.clientFor("alpha")
	for _, tool := range []string{ToolCallTool, ToolListTools, ToolGetToolSchema, ToolWakeServer, ToolSleepServer} {
		alpha.fails(tool, map[string]any{"server": "vikunja", "tool": "echo"}, CodeUnknownServer)
	}
	if n := len(rec.requests()); n != 0 {
		t.Errorf("the upstream got %d requests for a bot without the server, want 0", n)
	}
	if got := serverNames(t, alpha); slices.Contains(got, "vikunja") {
		t.Errorf("alpha sees %v", got)
	}
}

// A bot that would need one instance more than the limit allows gets an error
// that says so (no value, nothing about the upstream), and the upstream is not
// reached for it.
func TestBotVarsLimitAtTheHub(t *testing.T) {
	e, rec := varsHubEnv(t, map[string]any{"@instances": 1})
	if res := callVikunja(e.clientFor("gary")); res.IsError {
		t.Fatalf("gary: %s", text(res))
	}
	before := len(rec.requests())
	msg := e.clientFor("hiwy").fails(ToolCallTool, map[string]any{"server": "vikunja", "tool": "echo", "arguments": map[string]any{"text": "hi"}}, CodeConfigError)
	if !strings.Contains(msg, "too many instances") || strings.Contains(msg, "tok-") {
		t.Errorf("message = %q, want one that names the limit and no value", msg)
	}
	if n := len(rec.requests()); n != before {
		t.Errorf("the upstream got %d requests for the bot over the limit, want none", n-before)
	}
	// gary still works.
	if res := callVikunja(e.clientFor("gary")); res.IsError {
		t.Errorf("gary after the refusal: %s", text(res))
	}
}
