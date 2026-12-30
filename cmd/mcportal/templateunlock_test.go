package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// templateSupervisor runs a real supervisor that never connects.
func templateSupervisor(t *testing.T, db *store.Store, js string) (*supervisor.Supervisor, *config.Config) {
	t.Helper()
	cfg, err := config.Parse([]byte(js), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	sv := supervisor.New(supervisor.Options{
		Store: db,
		Connector: supervisor.ConnectFunc(func(context.Context, *config.Server, time.Duration) (supervisor.Conn, error) {
			return nil, errors.New("no upstream in this test")
		}),
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sv.Run(ctx, cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return sv, cfg
}

// A server with bot variables is locked like any other: the questions about
// the configuration see the template, not the config error of its shell.
func TestTemplateUnlockQueries(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sv, _ := templateSupervisor(t, db, `{"mcpServers": {
		"tpl": {"url": "http://127.0.0.1:1/mcp?bot=${bot.name}", "unlock": {"tools": ["send"], "maxMinutes": 30}},
		"broken": {"url": "http://${bot.name}.invalid/mcp", "unlock": {"tools": ["send"], "maxMinutes": 30}},
		"faulty": {"url": "http://127.0.0.1:1/mcp?bot=${bot.name}", "image": "x", "unlock": {"tools": ["send"], "maxMinutes": 30}}}}`)

	if limit, ok := limitsOf(sv)("tpl"); limit != 30 || !ok {
		t.Errorf("limitsOf(tpl) = %d, %v, want 30, true", limit, ok)
	}
	if _, ok := limitsOf(sv)("broken"); ok {
		t.Error("limitsOf(broken): a server with a config error has limits")
	}
	// A template with a config error of its own stays out of service.
	if cfg, err := sv.OwnConfig("faulty"); err != nil || !cfg.PerBot || cfg.Error == "" {
		t.Fatalf("OwnConfig(faulty) = %+v, %v, want a template with a config error", cfg, err)
	}
	if _, ok := limitsOf(sv)("faulty"); ok {
		t.Error("limitsOf(faulty): a server with a config error has limits")
	}
	locked := toolLockedOf(sv)
	if !locked("tpl", "send") || locked("tpl", "read") {
		t.Errorf("toolLockedOf(tpl): send %v, read %v, want true and false", locked("tpl", "send"), locked("tpl", "read"))
	}
	if got := lockedServers(sv)(); !slices.Equal(got, []string{"tpl"}) {
		t.Errorf("lockedServers = %v, want [tpl]", got)
	}
}

func TestTemplateUnlockUnlessReadOnly(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sv, cfg := templateSupervisor(t, db, `{"mcpServers": {
		"tpl": {"url": "http://127.0.0.1:1/mcp?bot=${bot.name}", "unlock": {"lockUnlessReadOnly": true}}}}`)
	locked := toolLockedOf(sv)
	if !locked("tpl", "read") || !locked("tpl", "write") {
		t.Error("without a known tool list every tool has to be locked")
	}
	tools, err := json.Marshal([]*mcp.Tool{{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, {Name: "write"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSnapshot(t.Context(), store.Snapshot{Server: "tpl", StartHash: cfg.Servers["tpl"].SnapshotHash(), Tools: tools, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if locked("tpl", "read") || !locked("tpl", "write") {
		t.Errorf("with a saved list: read %v, write %v, want false and true", locked("tpl", "read"), locked("tpl", "write"))
	}
}

// From the bot's request to the call, through the whole server: the window of
// a template is granted and survives the next sweep.
func TestTemplateUnlockThroughHub(t *testing.T) {
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(up.Close)
	js, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"tpl": map[string]any{"url": up.URL + "/mcp?bot=${bot.name}", "unlock": map[string]any{"tools": []string{"echo"}, "maxMinutes": 30}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := writeConfig(t, string(js))
	data := testData(t)
	_, base, _ := startServe(t, cfgPath)
	cs := connectHub(t, base)
	tool := func(name string, args map[string]any) (bool, string) {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out, _ := json.Marshal(res)
		return !res.IsError, string(out)
	}
	echo := map[string]any{"server": "tpl", "tool": "echo", "arguments": map[string]any{"text": "hi"}}

	if ok, out := tool("request_unlock", map[string]any{"server": "tpl", "tool": "echo", "minutes": 10}); !ok {
		t.Fatalf("request_unlock: %s", out)
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reqs, err := db.ListRequests(t.Context(), true)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("ListRequests = %v, %v, want one", reqs, err)
	}
	var stdout, stderr bytes.Buffer
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfgPath, "MCPORTAL_DATA": data}[k]
	}
	if code := run(t.Context(), []string{"unlock", "grant", reqs[0].ID}, strings.NewReader(""), &stdout, &stderr, getenv); code != 0 {
		t.Fatalf("unlock grant = %d, %s", code, stderr.String())
	}
	if ok, out := tool("call_tool", echo); !ok {
		t.Fatalf("call_tool in the window: %s", out)
	}
	// Longer than the sweep interval: one more tick has passed.
	time.Sleep(6 * time.Second)
	if _, ok, err := windowUntil(t.Context(), db, "test-bot", "tpl", "echo"); err != nil || !ok {
		t.Errorf("windowUntil after a sweep = %v, %v, want the window", ok, err)
	}
	if ok, out := tool("call_tool", echo); !ok {
		t.Errorf("call_tool after a sweep: %s", out)
	}
}
