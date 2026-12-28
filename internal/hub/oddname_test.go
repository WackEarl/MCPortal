package hub

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/supervisor"
)

// A locked, unpinned server whose tools are not known reads its list for a
// name that few tools have, and only then.
func TestOddToolNameReadsTheList(t *testing.T) {
	for _, tt := range []struct {
		name, tool string
		code       Code
		reads      bool
	}{
		{"made up", "read\u202egnp.txt\x1b[2J", CodeUnknownTool, true},
		{"real slash", "a/b", CodeLocked, true},
		{"normal", "read_file", CodeLocked, false},
		{"too long", strings.Repeat("/", maxTypedLen+1), CodeUnknownTool, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pe := newPinEnv(t, map[string]any{"mail": map[string]any{"command": "x", "unlock": map[string]any{"lockUnlessReadOnly": true}}},
				map[string][]*mcp.Tool{"mail": {pinTool("a/b", "Slash.", false), pinTool("read_file", "Read.", false)}})
			pe.fails(ToolCallTool, map[string]any{"server": "mail", "tool": tt.tool, "arguments": map[string]any{"text": "x"}}, tt.code)
			info, err := pe.sv.Info("mail")
			if err != nil {
				t.Fatal(err)
			}
			if info.ToolsKnown != tt.reads || (info.Status == supervisor.StatusSleeping) == tt.reads {
				t.Errorf("status %q, tools known %v, want the list read: %v", info.Status, info.ToolsKnown, tt.reads)
			}
			requests, err := pe.store.ListRequests(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			audit, err := pe.store.ListAudit(t.Context(), 100, "")
			if err != nil {
				t.Fatal(err)
			}
			if tt.code == CodeUnknownTool && (len(requests) != 0 || len(audit) != 0) {
				t.Errorf("requests = %+v, audit = %+v, want none", requests, audit)
			}
			if tt.code == CodeLocked && (len(requests) != 1 || requests[0].Tool != tt.tool) {
				t.Errorf("requests = %+v, want one for %q", requests, tt.tool)
			}
		})
	}
}
