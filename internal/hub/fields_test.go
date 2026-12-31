package hub

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// list_tools and get_tool_schema send no key for what a tool does not have;
// "locked": false is a statement and always there.
func TestEmptyFieldsAreLeftOut(t *testing.T) {
	schema := map[string]any{"type": "object"}
	bare := &mcp.Tool{Name: "bare", InputSchema: schema}
	full := &mcp.Tool{
		Name: "full", Title: "Full", Description: "Has it all.", InputSchema: schema, OutputSchema: schema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}
	pe := newPinEnv(t, pinServers(), map[string][]*mcp.Tool{"plain": {bare, full}, "mail": {bare}})
	pe.approve("mail", bare)
	pe.toolNames("mail") // starts the server
	pe.relist("mail", &mcp.Tool{Name: "bare", Description: "Changed.", InputSchema: schema})

	answer := func(tool string, args map[string]any) map[string]any {
		res := pe.call(tool, args)
		var out map[string]any
		if err := json.Unmarshal([]byte(text(res)), &out); err != nil {
			t.Fatalf("%s: %v: %q", tool, err, text(res))
		}
		return out
	}
	listed := func(server string) []map[string]any {
		var out []map[string]any
		for _, e := range answer(ToolListTools, map[string]any{"server": server})["tools"].([]any) {
			out = append(out, e.(map[string]any))
		}
		return out
	}
	keys := func(name string, got map[string]any, want ...string) {
		slices.Sort(want)
		if k := slices.Sorted(maps.Keys(got)); !slices.Equal(k, want) {
			t.Errorf("%s has the keys %v, want %v", name, k, want)
		}
		if v, ok := got["locked"]; ok && v != false {
			t.Errorf("%s: locked = %v", name, v)
		}
	}

	plain := listed("plain")
	keys("list_tools bare", plain[0], "name")
	keys("list_tools full", plain[1], "name", "description", "annotations", "hasOutputSchema")
	keys("list_tools changed", listed("mail")[0], "name", "changePending")
	get := func(server, tool string) map[string]any {
		return answer(ToolGetToolSchema, map[string]any{"server": server, "tool": tool})
	}
	keys("get_tool_schema bare", get("plain", "bare"), "server", "name", "inputSchema", "locked")
	keys("get_tool_schema full", get("plain", "full"), "server", "name", "title", "description", "inputSchema", "outputSchema", "annotations", "locked")
	keys("get_tool_schema changed", get("mail", "bare"), "server", "name", "inputSchema", "locked", "changePending")
}
