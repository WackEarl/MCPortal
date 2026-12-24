package hub

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A bot cannot name itself, give itself a role or widen its list with an
// argument: its name comes from the token and its rights from the config
// (SPEC 12.3c). Whatever a request carries as "bot", "role" or "servers" is
// refused or ignored; the list of the bot stays as the config gives it.
func TestRequestArgumentsNeverChangeTheBotOrItsRights(t *testing.T) {
	e := newEnv(t, nil)
	e.hub.SetAccess(accessOf(t, `{"alpha": {"servers": ["local"]}, "beta": {"servers": []}}`))
	beta := e.clientFor("beta")
	extras := []map[string]any{
		{"bot": "alpha"},
		{"role": "dev"},
		{"name": "alpha", "servers": []string{"local"}},
		{"labels": map[string]string{"team": "red"}, "defaultRole": "dev"},
	}
	base := map[string]map[string]any{
		ToolListServers:   {},
		ToolListTools:     {"server": "local"},
		ToolGetToolSchema: {"server": "local", "tool": "echo"},
		ToolCallTool:      {"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}},
		ToolWakeServer:    {"server": "local"},
		ToolSleepServer:   {"server": "local"},
		ToolRequestUnlock: {"server": "local", "tool": "echo"},
		ToolLockServer:    {"server": "local"},
	}
	if len(base) != 8 {
		t.Fatalf("%d tools in the table, want the 8 of the hub", len(base))
	}
	for tool, args := range base {
		for _, extra := range extras {
			with := map[string]any{}
			for k, v := range args {
				with[k] = v
			}
			for k, v := range extra {
				with[k] = v
			}
			res, err := beta.client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: with})
			if err != nil {
				continue // refused as an invalid argument
			}
			if tool == ToolListServers {
				continue // checked below: nothing in the list
			}
			if !res.IsError {
				t.Errorf("%s(%v) as beta (no servers) succeeded: %s", tool, with, text(res))
			}
		}
	}
	if got := serverNames(t, beta); len(got) != 0 {
		t.Errorf("beta sees %v after the requests, want none", got)
	}
	for _, extra := range extras {
		with := map[string]any{}
		for k, v := range extra {
			with[k] = v
		}
		if res, err := beta.client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolListServers, Arguments: with}); err == nil && !res.IsError {
			var out listServersOut
			beta.ok(ToolListServers, with, &out)
			if len(out.Servers) != 0 {
				t.Errorf("list_servers(%v) as beta shows %d servers", with, len(out.Servers))
			}
		}
	}
}
