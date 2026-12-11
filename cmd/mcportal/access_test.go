package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// The bot's server list follows the config file without a restart, on a
// session that is already open.
func TestBotAccessThroughServeReloads(t *testing.T) {
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	defer up.Close()
	config := func(bots string) string {
		servers, _ := json.Marshal(map[string]any{"s1": map[string]any{"url": up.URL}, "s2": map[string]any{"url": up.URL}, "s3": map[string]any{"url": up.URL}})
		return `{"mcpServers": ` + string(servers) + `, "bots": ` + bots + `}`
	}
	path := writeConfig(t, config(`{"test-bot": {"servers": ["s1"]}}`))
	_, base, _ := startServe(t, path)
	cs := connectHub(t, base)

	visible := func() []string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_servers"})
		if err != nil || res.IsError {
			t.Fatalf("list_servers: %v %+v", err, res)
		}
		data, _ := json.Marshal(res.StructuredContent)
		var out struct {
			Servers []struct{ Name string } `json:"servers"`
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, s := range out.Servers {
			names = append(names, s.Name)
		}
		slices.Sort(names)
		return names
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			got := strings.Join(visible(), ",")
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("list_servers = %q, want %q", got, want)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	rewrite := func(bots string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(config(bots)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	callCode := func(server string) string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": "x"}}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			return "ok"
		}
		data, _ := json.Marshal(res.StructuredContent)
		var p struct{ Code string }
		_ = json.Unmarshal(data, &p)
		return p.Code
	}

	waitFor("s1")
	if got := callCode("s2"); got != "unknown_server" {
		t.Errorf("call_tool(s2) = %q, want unknown_server", got)
	}
	if got := callCode("s1"); got != "ok" {
		t.Errorf("call_tool(s1) = %q, want ok", got)
	}

	rewrite(`{"test-bot": {"servers": ["s1", "s2"]}}`)
	waitFor("s1,s2")
	if got := callCode("s2"); got != "ok" {
		t.Errorf("after the reload call_tool(s2) = %q, want ok", got)
	}
	if got := callCode("s3"); got != "unknown_server" {
		t.Errorf("call_tool(s3) = %q, want unknown_server", got)
	}

	// A typo in the entry closes everything for the bot, never opens it.
	rewrite(`{"test-bot": {"server": ["s1", "s2"]}}`)
	waitFor("")
	if got := callCode("s1"); got != "unknown_server" {
		t.Errorf("with a broken entry call_tool(s1) = %q, want unknown_server", got)
	}

	// An invalid bots object keeps the previous config (here: the closed one),
	// removing the object opens everything.
	rewrite(`{"Test-Bot": {"servers": ["s1"]}}`)
	time.Sleep(3 * time.Second)
	waitFor("")
	rewrite(`{}`)
	waitFor("s1,s2,s3")
}

// A list for a name without an active token is most likely a typo; serve
// says so.
func TestWarnUnknownBots(t *testing.T) {
	db, err := store.Open(t.Context(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, bot := range []string{"active-bot", "revoked-bot"} {
		_, hash, prefix := auth.NewToken()
		if err := db.CreateClient(t.Context(), bot, hash, prefix, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RevokeClient(t.Context(), "revoked-bot", "test"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(`{"mcpServers": {"s": {"command": "x"}}, "bots": {"active-bot": {"servers": ["s"]}, "revoked-bot": {"servers": []}, "tset-bot": {"servers": []}}}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	warnUnknownBots(t.Context(), slog.New(slog.NewTextHandler(&buf, nil)), db, cfg.Access)
	got := buf.String()
	for bot, want := range map[string]bool{"active-bot": false, "revoked-bot": true, "tset-bot": true} {
		if has := strings.Contains(got, "bot="+bot+"\n") || strings.HasSuffix(got, "bot="+bot); has != want {
			t.Errorf("bot %s reported = %v, want %v:\n%s", bot, has, want, got)
		}
	}
	buf.Reset()
	warnUnknownBots(t.Context(), slog.New(slog.NewTextHandler(&buf, nil)), db, (&config.Config{}).Access)
	if buf.Len() != 0 {
		t.Errorf("without lists: log %q", buf.String())
	}
}
