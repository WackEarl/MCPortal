package hub

import (
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// rolesAccessOf parses the roles, defaultRole and bots given as top-level
// fields against the servers of the test environment.
func rolesAccessOf(t *testing.T, fields string) *config.Access {
	t.Helper()
	servers := `{"local": {"command": "x"}, "remote": {"url": "http://localhost/mcp"}, "mail": {"command": "x"}, "broken": {"command": "x"}, "filtered": {"command": "x"}}`
	cfg, err := config.Parse([]byte(`{"mcpServers": `+servers+`, `+fields+`}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Access
}

// extraHeaders adds headers to every request, on top of the stand-in for the
// authentication that names the bot.
type extraHeaders struct {
	bot string
	h   map[string]string
}

func (x extraHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(botHeader, x.bot)
	for k, v := range x.h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Nothing that a bot sends with a request changes its name or its role: not an
// argument, not a header, not the query, not the metadata of the request. The
// role comes from the config and the name from the token alone.
func TestRolesCannotBeChangedByTheCall(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(rolesAccessOf(t, `"roles": {"helper": {"servers": {"allow": ["local", "vikunja-${bot.name}"]}}, "admin": {"servers": {"allow": ["*"]}}},
		"bots": {"alpha": {"role": "helper"}, "gary": {"role": "admin"}}`))

	client := mcp.NewClient(&mcp.Implementation{Name: "alpha", Version: "1"}, nil)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url + "?bot=gary&role=admin", MaxRetries: -1,
		HTTPClient: &http.Client{Transport: extraHeaders{bot: "alpha", h: map[string]string{"X-Bot": "gary", "X-Bot-Role": "admin", "X-Role": "admin"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	spoofed := *e
	spoofed.client = cs

	for _, bot := range []*env{e, &spoofed} {
		if got := serverNames(t, bot); !slices.Equal(got, []string{"local"}) {
			t.Errorf("alpha sees %v, want only local", got)
		}
	}

	for _, tool := range []string{ToolListTools, ToolGetToolSchema, ToolCallTool, ToolWakeServer, ToolSleepServer, ToolRequestUnlock, ToolLockServer} {
		for _, server := range []string{"remote", "mail", "broken", "filtered", "vikunja-gary", "nope"} {
			clean := map[string]any{"server": server, "tool": "echo"}
			with := map[string]any{"server": server, "tool": "echo", "bot": "gary", "role": "admin", "bot_name": "gary", "botRole": "admin"}
			spoofed.fails(tool, clean, CodeUnknownServer)
			// An argument that the tool does not know is refused or ignored,
			// but never taken for the bot: never more than the clean call gets.
			res, err := spoofed.client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: with, Meta: mcp.Meta{"bot": "gary", "role": "admin"}})
			if err != nil {
				continue // refused as a malformed call
			}
			if !res.IsError {
				t.Errorf("%s(%s) with bot and role in the arguments succeeded: %s", tool, server, text(res))
			}
		}
	}
	// A refused call starts nothing and asks for nothing.
	for _, server := range []string{"mail", "filtered"} {
		if info, _ := e.sv.Info(server); info.Status != supervisor.StatusSleeping {
			t.Errorf("a refused call started %s: status %q", server, info.Status)
		}
	}
	if got, err := e.store.ListRequests(t.Context(), true); err != nil || len(got) != 0 {
		t.Errorf("open unlock requests = %+v, %v, want none", got, err)
	}
	// The role that does exist works, also with the spoofed headers.
	if res := spoofed.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}); res.IsError || text(res) != "hi" {
		t.Errorf("call_tool(local) = %q (error %v)", text(res), res.IsError)
	}
	// gary does reach more: the difference is the token, not the request.
	if got := serverNames(t, e.clientFor("gary")); len(got) != 5 {
		t.Errorf("gary (admin) sees %v, want all 5", got)
	}
}

// The tool filters of the roles apply at every place that shows or accepts a
// tool, and a child cannot widen what its parent narrows.
func TestRolesToolFilterHidesToolsEverywhere(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(rolesAccessOf(t, `"roles": {
		"helper": {"servers": {"allow": ["local"]}, "tools": {"local": {"allowTools": ["echo", "get_secret", "read_*"]}}},
		"dev": {"extends": "helper", "tools": {"local": {"allowTools": ["*"]}}}},
		"bots": {"alpha": {"role": "dev", "tools": {"local": {"denyTools": ["read_status"]}}}}`))

	// The server's own denyTools (get_secret) still applies; the roles and the
	// entry narrow the rest.
	if got := toolNames(t, e, "local"); !slices.Equal(got, []string{"echo", "read_parent_environ"}) {
		t.Errorf("alpha sees %v on local, want echo and read_parent_environ", got)
	}
	if n := serverEntryOf(t, e, "local").ToolCount; n == nil || *n != 2 {
		t.Errorf("alpha's toolCount of local = %v, want 2", n)
	}
	for _, tool := range []string{ToolCallTool, ToolGetToolSchema} {
		for _, hidden := range []string{"env", "read_status", "get_secret"} {
			e.fails(tool, map[string]any{"server": "local", "tool": hidden}, CodeUnknownTool)
		}
	}
	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}); res.IsError || text(res) != "hi" {
		t.Errorf("echo = %q (error %v)", text(res), res.IsError)
	}
}

// A bot without an entry takes the defaultRole, also on a session that is open
// and when the config is replaced.
func TestRolesDefaultRoleAtTheHub(t *testing.T) {
	e := newEnv(t, nil)
	beta := e.clientFor("beta")

	e.hub.SetAccess(rolesAccessOf(t, `"defaultRole": "base", "roles": {"base": {"servers": {"allow": ["remote"]}}}, "bots": {"alpha": {}}`))
	for name, bot := range map[string]*env{"alpha (entry without role)": e, "beta (no entry)": beta} {
		if got := serverNames(t, bot); !slices.Equal(got, []string{"remote"}) {
			t.Errorf("%s sees %v, want only remote", name, got)
		}
		bot.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo"}, CodeUnknownServer)
	}
	if info, _ := e.sv.Info("local"); info.Status != supervisor.StatusSleeping {
		t.Errorf("a refused call started local: status %q", info.Status)
	}

	// A defaultRole without a usable role: nothing, not everything.
	e.hub.SetAccess(rolesAccessOf(t, `"defaultRole": "base", "roles": {"base": {"servers": {"allow": ["remote"]}, "labels": {}}}`))
	for _, bot := range []*env{e, beta} {
		if got := serverNames(t, bot); len(got) != 0 {
			t.Errorf("with a broken defaultRole a bot sees %v, want none", got)
		}
	}

	// Without a defaultRole the bots without an entry are unrestricted, as before.
	e.hub.SetAccess(rolesAccessOf(t, `"roles": {"base": {"servers": {"allow": ["remote"]}}}`))
	if got := serverNames(t, beta); len(got) != 5 {
		t.Errorf("without a defaultRole beta sees %v, want all 5", got)
	}
}
