package hub

import (
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolsNamed(names ...string) []*mcp.Tool {
	out := make([]*mcp.Tool, len(names))
	for i, n := range names {
		out[i] = &mcp.Tool{Name: n}
	}
	return out
}

func TestSuggestTools(t *testing.T) {
	visible := toolsNamed("echo", "read_status", "read_logs", "send_mail", "list_servers")
	tests := []struct {
		name  string
		typed string
		want  []string
	}{
		{"typo", "ecoh", []string{"echo"}},
		{"case and separators", "Read-Status", []string{"read_status"}},
		{"prefix", "read_", []string{"read_logs", "read_status"}},
		{"too far", "completely_different", nil},
		{"exact visible name", "echo", nil},
		{"empty", "", nil},
		{"two letters never match by prefix", "se", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := suggestTools(tc.typed, visible); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("suggestTools(%q) = %v, want %v", tc.typed, got, tc.want)
			}
		})
	}
	if got := suggestTools("read", toolsNamed("read_a", "read_b", "read_c", "read_d", "read_e")); len(got) != maxSuggestions {
		t.Errorf("got %d suggestions, want at most %d", len(got), maxSuggestions)
	}
}

// A tool that is filtered for the bot must never appear in an error.
func TestUnknownToolSuggestionsDoNotLeakFilteredTools(t *testing.T) {
	e := newEnv(t, nil)
	var out struct {
		Tools []toolEntry `json:"tools"`
	}
	e.ok(ToolListTools, map[string]any{"server": "local"}, &out)
	for _, tl := range out.Tools {
		if tl.Name == "get_secret" {
			t.Fatal("get_secret must be filtered on server local")
		}
	}
	// get_secret exists upstream but is denied: a close typo must not name it.
	for _, tool := range []string{"get_secret", "get_secrt", "get_secretz"} {
		for _, name := range []string{ToolCallTool, ToolGetToolSchema} {
			msg := e.fails(name, map[string]any{"server": "local", "tool": tool}, CodeUnknownTool)
			if strings.Contains(msg, "did you mean") && strings.Contains(msg, "get_secret\"") {
				t.Errorf("%s(%q) = %q, offers the filtered tool", name, tool, msg)
			}
		}
	}
	// Only allowTools: echo is visible on "filtered"; nothing else is offered.
	msg := e.fails(ToolCallTool, map[string]any{"server": "filtered", "tool": "env"}, CodeUnknownTool)
	for _, hidden := range []string{"slow", "crash", "ids", "send_mail", "get_secret", "read_status", "raw_args"} {
		if strings.Contains(msg, `"`+hidden+`"`+"?") || strings.Contains(msg, `"`+hidden+`",`) {
			t.Errorf("message %q offers the filtered tool %q", msg, hidden)
		}
	}
	// A typo of a visible tool is helped, through call_tool and get_tool_schema.
	for _, name := range []string{ToolCallTool, ToolGetToolSchema} {
		msg := e.fails(name, map[string]any{"server": "local", "tool": "ecoh"}, CodeUnknownTool)
		if !strings.Contains(msg, `did you mean "echo"`) {
			t.Errorf("%s(ecoh) = %q, want a suggestion for echo", name, msg)
		}
	}
}
