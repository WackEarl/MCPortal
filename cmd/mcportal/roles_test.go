package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// rolesServe starts serve with a config made of servers (all pointing to one
// fake upstream) and the given top-level fields, and returns a session of the
// test bot, a function that rewrites the config and the way to wait for what
// the bot sees.
type rolesServe struct {
	t    *testing.T
	up   *httptest.Server
	path string
	cs   *mcp.ClientSession
}

func (r *rolesServe) config(servers []string, fields string) string {
	m := map[string]any{}
	for _, s := range servers {
		m[s] = map[string]any{"url": r.up.URL}
	}
	js, _ := json.Marshal(m)
	return `{"mcpServers": ` + string(js) + `, ` + fields + `}`
}

func startRolesServe(t *testing.T, servers []string, fields string) *rolesServe {
	t.Helper()
	up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil))
	t.Cleanup(up.Close)
	r := &rolesServe{t: t, up: up}
	r.path = writeConfig(t, r.config(servers, fields))
	_, base, _ := startServe(t, r.path)
	r.cs = connectHub(t, base)
	return r
}

func (r *rolesServe) rewrite(servers []string, fields string) {
	r.t.Helper()
	if err := os.WriteFile(r.path, []byte(r.config(servers, fields)), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rolesServe) visible() string {
	r.t.Helper()
	res, err := r.cs.CallTool(r.t.Context(), &mcp.CallToolParams{Name: "list_servers"})
	if err != nil || res.IsError {
		r.t.Fatalf("list_servers: %v %+v", err, res)
	}
	data, _ := json.Marshal(res.StructuredContent)
	var out struct {
		Servers []struct{ Name string } `json:"servers"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		r.t.Fatal(err)
	}
	names := []string{}
	for _, s := range out.Servers {
		names = append(names, s.Name)
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

func (r *rolesServe) waitFor(want string) {
	r.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got := r.visible()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("list_servers = %q, want %q", got, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *rolesServe) callCode(server string) string {
	r.t.Helper()
	res, err := r.cs.CallTool(r.t.Context(), &mcp.CallToolParams{Name: "call_tool", Arguments: map[string]any{"server": server, "tool": "echo", "arguments": map[string]any{"text": "x"}}})
	if err != nil {
		r.t.Fatal(err)
	}
	if !res.IsError {
		return "ok"
	}
	data, _ := json.Marshal(res.StructuredContent)
	var p struct{ Code string }
	_ = json.Unmarshal(data, &p)
	return p.Code
}

const rolesReloadRoles = `"roles": {"exact": {"servers": {"allow": ["s1", "s2"]}}, "star": {"servers": {"allow": ["*"]}}, "mine": {"servers": {"allow": ["mine-${bot.name}"]}}}`

// The role of a bot follows the config file without a restart, on a session
// that is already open: a changed role, a new server (visible at once to a role
// with "*", not to a role with exact names) and the defaultRole.
func TestRolesReload(t *testing.T) {
	r := startRolesServe(t, []string{"s1", "s2", "s3"}, rolesReloadRoles+`, "bots": {"test-bot": {"role": "exact"}}`)
	r.waitFor("s1,s2")
	if got := r.callCode("s3"); got != "unknown_server" {
		t.Errorf("call_tool(s3) = %q, want unknown_server", got)
	}
	if got := r.callCode("s1"); got != "ok" {
		t.Errorf("call_tool(s1) = %q, want ok", got)
	}

	// The role of the bot changes.
	r.rewrite([]string{"s1", "s2", "s3"}, rolesReloadRoles+`, "bots": {"test-bot": {"role": "star"}}`)
	r.waitFor("s1,s2,s3")
	if got := r.callCode("s3"); got != "ok" {
		t.Errorf("after the change call_tool(s3) = %q, want ok", got)
	}

	// A new server: open to the role with "*" at once, closed to exact names.
	r.rewrite([]string{"s1", "s2", "s3", "s4"}, rolesReloadRoles+`, "bots": {"test-bot": {"role": "star"}}`)
	r.waitFor("s1,s2,s3,s4")
	r.rewrite([]string{"s1", "s2", "s3", "s4"}, rolesReloadRoles+`, "bots": {"test-bot": {"role": "exact"}}`)
	r.waitFor("s1,s2")
	if got := r.callCode("s4"); got != "unknown_server" {
		t.Errorf("call_tool(s4) = %q, want unknown_server", got)
	}

	// No entry any more: the defaultRole, with the placeholder for this bot.
	r.rewrite([]string{"s1", "s2", "mine-test-bot", "mine-other"}, rolesReloadRoles+`, "defaultRole": "mine"`)
	r.waitFor("mine-test-bot")

	// A broken defaultRole closes everything; removing it opens everything.
	r.rewrite([]string{"s1", "s2"}, rolesReloadRoles+`, "defaultRole": "gone"`)
	r.waitFor("")
	r.rewrite([]string{"s1", "s2"}, rolesReloadRoles)
	r.waitFor("s1,s2")
}

// A config with an invalid structure of roles is refused: validate exits with 1,
// and a running server keeps the previous config instead of opening anything.
func TestRolesCannotReloadAnInvalidStructure(t *testing.T) {
	r := startRolesServe(t, []string{"s1", "s2"}, `"roles": {"r": {"servers": {"allow": ["s1"]}}}, "defaultRole": "r"`)
	r.waitFor("s1")
	for name, fields := range map[string]string{
		"roles a list":          `"roles": [], "defaultRole": "r"`,
		"role listed twice":     `"roles": {"r": {}, "r": {"servers": {"allow": ["*"]}}}, "defaultRole": "r"`,
		"roles listed twice":    `"roles": {"r": {}}, "roles": {"r": {"servers": {"allow": ["*"]}}}, "defaultRole": "r"`,
		"defaultRole a number":  `"roles": {"r": {"servers": {"allow": ["*"]}}}, "defaultRole": 1`,
		"typo role":             `"role": {"r": {"servers": {"allow": ["*"]}}}, "defaultRole": "r"`,
		"typo defaultrole":      `"roles": {"r": {"servers": {"allow": ["*"]}}}, "defaultrole": "r"`,
		"role name with a star": `"roles": {"r*": {"servers": {"allow": ["*"]}}}, "defaultRole": "r"`,
	} {
		bad := writeConfig(t, r.config([]string{"s1", "s2"}, fields))
		if code, out, errOut := runCLI(t, "validate", "--config", bad); code != 1 || out != "" || !strings.HasPrefix(errOut, "config: ") {
			t.Errorf("%s: validate = %d, %q, %q; want 1 with a config error", name, code, out, errOut)
		}
		r.rewrite([]string{"s1", "s2"}, fields)
		time.Sleep(1500 * time.Millisecond)
		if got := r.visible(); got != "s1" {
			t.Errorf("%s: after the invalid config the bot sees %q, want the previous s1", name, got)
		}
	}
	// A valid change afterwards is applied again.
	r.rewrite([]string{"s1", "s2"}, `"roles": {"r": {"servers": {"allow": ["s1", "s2"]}}}, "defaultRole": "r"`)
	r.waitFor("s1,s2")
}

// A bot that asks for a server through a call cannot change its role. The hub
// tests cover every tool; here the whole path with the token and the config
// file: the bot with a role sees nothing else.
func TestRolesCannotBeChangedByTheCallThroughServe(t *testing.T) {
	r := startRolesServe(t, []string{"s1", "s2"}, `"roles": {"r": {"servers": {"allow": ["s1"]}}, "admin": {"servers": {"allow": ["*"]}}}, "bots": {"test-bot": {"role": "r"}}`)
	r.waitFor("s1")
	res, err := r.cs.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "call_tool",
		Arguments: map[string]any{"server": "s2", "tool": "echo", "arguments": map[string]any{"text": "x"}, "bot": "gary", "role": "admin"},
		Meta:      mcp.Meta{"bot": "gary", "role": "admin"},
	})
	if err == nil && !res.IsError {
		t.Errorf("call_tool(s2) with role admin in the call succeeded")
	}
	if got := r.callCode("s2"); got != "unknown_server" {
		t.Errorf("call_tool(s2) = %q, want unknown_server", got)
	}
}
