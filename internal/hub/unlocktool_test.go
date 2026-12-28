package hub

import (
	"context"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/store"
)

type brokenPins struct{}

func (brokenPins) ToolPins(context.Context, string) (map[string]store.ToolPin, error) {
	return nil, errors.New("disk")
}

func lockedPinServers() map[string]any {
	return map[string]any{"mail": map[string]any{"command": "x", "pinTools": true, "unlock": map[string]any{"tools": []string{"send*"}}}}
}

func noRequests(t *testing.T, e *env) {
	t.Helper()
	if got, err := e.store.ListRequests(t.Context(), false); err != nil || len(got) != 0 {
		t.Errorf("unlock requests = %+v, %v, want none", got, err)
	}
}

func TestRequestUnlockUnknownTool(t *testing.T) {
	e := newEnv(t, nil)
	e.ok(ToolListTools, map[string]any{"server": "mail"}, &struct{}{})
	e.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_nothing", "minutes": 5}, CodeUnknownTool)
	noRequests(t, e)
}

func TestRequestUnlockUnknownToolOfAPinnedServer(t *testing.T) {
	send, other := pinTool("send", "Send.", false), pinTool("send_all", "Send all.", false)
	pe := newPinEnv(t, lockedPinServers(), map[string][]*mcp.Tool{"mail": {send, other}})
	pe.approve("mail", send)
	// The list of the server is not known yet: it is read.
	for _, tool := range []string{"send_all", "send_nothing"} {
		pe.fails(ToolRequestUnlock, map[string]any{"server": "mail", "tool": tool, "minutes": 5}, CodeUnknownTool)
	}
	noRequests(t, pe.env)
	if info, err := pe.sv.Info("mail"); err != nil || !info.ToolsKnown {
		t.Errorf("tools known = %v, %v, want the list read", info.ToolsKnown, err)
	}
	pe.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send", "minutes": 5}, &struct{}{})
}

func TestRequestUnlockUnknownToolWithUnreadablePins(t *testing.T) {
	pe := newPinEnvWith(t, lockedPinServers(), map[string][]*mcp.Tool{"mail": {pinTool("send", "Send.", false)}}, brokenPins{})
	args := map[string]any{"server": "mail", "tool": "send"}
	call := pe.fails(ToolCallTool, args, CodeConfigError)
	if got := pe.fails(ToolRequestUnlock, args, CodeConfigError); got != call {
		t.Errorf("request_unlock = %q, call_tool = %q, want the same", got, call)
	}
	noRequests(t, pe.env)
}

// Without a known list of a server that is not pinned nothing says whether the
// tool exists, so the request is made.
func TestRequestUnlockUnknownToolListNotKnown(t *testing.T) {
	e := newEnv(t, nil)
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_nothing", "minutes": 5}, &struct{}{})
}
