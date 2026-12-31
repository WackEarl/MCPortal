package hub

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// list_tools sends only the hints that differ from the MCP default.
func TestListToolsLeavesOutDefaultHints(t *testing.T) {
	schema := map[string]any{"type": "object"}
	yes, no := true, false
	cases := []struct {
		name string
		in   mcp.ToolAnnotations
		want string // the raw annotations in list_tools, "" for no key
	}{
		{"defaults", mcp.ToolAnnotations{DestructiveHint: &yes, OpenWorldHint: &yes}, ""},
		{"title", mcp.ToolAnnotations{Title: "Title"}, ""},
		{"read_only", mcp.ToolAnnotations{ReadOnlyHint: true}, `{"readOnlyHint":true}`},
		{"additive", mcp.ToolAnnotations{DestructiveHint: &no}, `{"destructiveHint":false}`},
		{"idempotent", mcp.ToolAnnotations{IdempotentHint: true}, `{"idempotentHint":true}`},
		{"closed", mcp.ToolAnnotations{OpenWorldHint: &no}, `{"openWorldHint":false}`},
		{"all", mcp.ToolAnnotations{Title: "All", ReadOnlyHint: true, DestructiveHint: &no, IdempotentHint: true, OpenWorldHint: &no},
			`{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":true}`},
		{"contradiction", mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes},
			`{"destructiveHint":true,"readOnlyHint":true}`},
	}
	var tools []*mcp.Tool
	for _, c := range cases {
		tools = append(tools, &mcp.Tool{Name: c.name, InputSchema: schema, Annotations: &c.in})
	}
	servers := pinServers()
	servers["locked"] = map[string]any{"command": "x", "unlock": map[string]any{"lockUnlessReadOnly": true}}
	// "defaults", the first case, spells every default out and must stay locked.
	pe := newPinEnv(t, servers, map[string][]*mcp.Tool{"plain": tools, "locked": tools[:1]})

	var listed struct {
		Tools []map[string]json.RawMessage `json:"tools"`
	}
	raw := text(pe.call(ToolListTools, map[string]any{"server": "plain"}))
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		t.Fatalf("list_tools: %v: %q", err, raw)
	}
	got := map[string]string{}
	for _, e := range listed.Tools {
		var name string
		_ = json.Unmarshal(e["name"], &name)
		got[name] = canonical(t, e["annotations"])
	}
	for _, c := range cases {
		if a, ok := got[c.name]; !ok || a != c.want {
			t.Errorf("%s: listed %v, annotations %q, want %q", c.name, ok, a, c.want)
		}
	}

	var full map[string]json.RawMessage
	raw = text(pe.call(ToolGetToolSchema, map[string]any{"server": "plain", "tool": "all"}))
	if err := json.Unmarshal([]byte(raw), &full); err != nil {
		t.Fatalf("get_tool_schema: %v: %q", err, raw)
	}
	want := `{"destructiveHint":false,"idempotentHint":true,"openWorldHint":false,"readOnlyHint":true,"title":"All"}`
	if a := canonical(t, full["annotations"]); a != want {
		t.Errorf("get_tool_schema annotations = %s, want %s", a, want)
	}

	raw = text(pe.call(ToolListTools, map[string]any{"server": "locked"}))
	if want := `"tools":[{"name":"defaults","locked":true}]`; !strings.Contains(raw, want) {
		t.Errorf("list_tools of the locked server = %s, want %s", raw, want)
	}
	pe.fails(ToolCallTool, map[string]any{"server": "locked", "tool": "defaults"}, CodeLocked)
}

// canonical returns raw with sorted keys, "" if there is nothing.
func canonical(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	if raw == nil {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
