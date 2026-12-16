package hub

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// failingStarts makes the first starts of one server fail.
type failingStarts struct {
	supervisor.Connector
	server string
	left   atomic.Int32
}

func (f *failingStarts) Connect(ctx context.Context, srv *config.Server, handshake time.Duration) (supervisor.Conn, error) {
	if srv.Name == f.server && f.left.Add(-1) >= 0 {
		return nil, errors.New("start failed")
	}
	return f.Connector.Connect(ctx, srv, handshake)
}

// usedGrants counts the audit entries that say a grant of alpha was used.
func usedGrants(t *testing.T, e *env) int {
	t.Helper()
	entries, err := e.store.ListAudit(t.Context(), 100, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range entries {
		if a.Event == "grant_used" {
			n++
		}
	}
	return n
}

// approveOnce asks for the call and approves it as a single call.
func approveOnce(t *testing.T, e *env, callArgs map[string]any) {
	t.Helper()
	u := lockedDetail(t, e.call(ToolCallTool, callArgs))
	if _, err := e.unlock.Decide(t.Context(), u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
}

// A single-call grant is used up when the call is sent, not before: if the
// server cannot be started the call never leaves MCPortal, and the operator's
// approval must still be there for the next try.
func TestSingleCallGrantSurvivesAStartThatFails(t *testing.T) {
	var starts *failingStarts
	e := newEnvWith(t, nil, func(c supervisor.Connector) supervisor.Connector {
		starts = &failingStarts{Connector: c, server: "mail"}
		starts.left.Store(1)
		return starts
	})
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	approveOnce(t, e, callArgs)

	e.fails(ToolCallTool, callArgs, CodeServerDown)
	if n := usedGrants(t, e); n != 0 {
		t.Errorf("grant_used entries after a call that was never sent = %d, want 0", n)
	}
	res := e.call(ToolCallTool, callArgs)
	if res.IsError || text(res) != "sent to ops" {
		t.Fatalf("second call = %q (error %v), want the approved call to go through", text(res), res.IsError)
	}
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries after the call was sent = %d, want 1", n)
	}
	e.fails(ToolCallTool, callArgs, CodeLocked) // used up now
}

// Two calls that race for one single-call grant send the call once; the other
// one is told that it is locked again.
func TestSingleCallGrantIsUsedByOneParallelCall(t *testing.T) {
	e := newEnv(t, nil)
	callArgs := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}
	approveOnce(t, e, callArgs)

	const callers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	var sent, locked int
	for range callers {
		wg.Go(func() {
			res, err := e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: ToolCallTool, Arguments: callArgs})
			if err != nil {
				t.Errorf("CallTool error = %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !res.IsError && text(res) == "sent to ops":
				sent++
			case res.IsError && lockedCode(res):
				locked++
			default:
				t.Errorf("unexpected result %q (error %v)", text(res), res.IsError)
			}
		})
	}
	wg.Wait()
	if sent != 1 || locked != callers-1 {
		t.Errorf("parallel calls: sent %d, locked %d; want 1 and %d", sent, locked, callers-1)
	}
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries = %d, want 1", n)
	}
}

func lockedCode(res *mcp.CallToolResult) bool {
	sc, ok := res.StructuredContent.(map[string]any)
	return ok && sc["code"] == string(CodeLocked)
}

// A call that fails after it was sent has used its grant: the server may have
// acted on it, so the call is not repeated without a new approval.
func TestSingleCallGrantIsUsedWhenTheCallFailsAfterSending(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"ops": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": map[string]any{"tools": []string{"crash"}}},
	})
	callArgs := map[string]any{"server": "ops", "tool": "crash"}
	approveOnce(t, e, callArgs)

	e.fails(ToolCallTool, callArgs, CodeUpstreamError)
	if n := usedGrants(t, e); n != 1 {
		t.Errorf("grant_used entries after a call that was sent = %d, want 1", n)
	}
	e.fails(ToolCallTool, callArgs, CodeLocked)
}
