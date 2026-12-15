package hub

import (
	"testing"

	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// autoLockEnv has two servers with lockUnlessReadOnly: "auto" (the option
// alone) and "mixed" (the option and a pattern that also matches a tool that
// reports readOnlyHint: read_status).
func autoLockEnv(t *testing.T) *env {
	t.Helper()
	cmd, args := fakemcp.StdioCommand()
	return newEnv(t, map[string]any{
		"auto": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"unlock": map[string]any{"lockUnlessReadOnly": true}},
		"mixed": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"unlock": map[string]any{"lockUnlessReadOnly": true, "tools": []string{"read_*"}}},
	})
}

// count is the number of calls that reached the backend.
func (s *retrySpy) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.noRetry)
}

type toolsOut struct {
	Tools []toolEntry `json:"tools"`
}

func lockedByName(t *testing.T, e *env, server string) map[string]bool {
	t.Helper()
	var out toolsOut
	e.ok(ToolListTools, map[string]any{"server": server}, &out)
	got := map[string]bool{}
	for _, tool := range out.Tools {
		got[tool.Name] = tool.Locked
	}
	return got
}

func TestLockUnlessReadOnlyListsLockedTools(t *testing.T) {
	e := autoLockEnv(t)
	got := lockedByName(t, e, "auto")
	if got["read_status"] {
		t.Error("auto: read_status reports readOnlyHint and is locked, want open")
	}
	for _, name := range []string{"echo", "send_mail", "fail", "get_secret", "spawn"} {
		if locked, ok := got[name]; !ok || !locked {
			t.Errorf("auto: %s (no readOnlyHint) locked = %v (listed %v), want locked", name, locked, ok)
		}
	}
	// A hint never opens a tool that a pattern of "tools" names.
	if got := lockedByName(t, e, "mixed"); !got["read_status"] || !got["echo"] {
		t.Errorf("mixed: read_status/echo locked = %v/%v, want both locked", got["read_status"], got["echo"])
	}
	// get_tool_schema agrees with list_tools.
	for tool, want := range map[string]bool{"read_status": false, "echo": true} {
		var schema struct {
			Locked bool `json:"locked"`
		}
		e.ok(ToolGetToolSchema, map[string]any{"server": "auto", "tool": tool}, &schema)
		if schema.Locked != want {
			t.Errorf("get_tool_schema(auto, %s).locked = %v, want %v", tool, schema.Locked, want)
		}
	}
	var list listServersOut
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		switch s.Name {
		case "auto", "mixed":
			if !s.Locked || !s.LockedUnlessReadOnly {
				t.Errorf("%s = %+v, want locked with lockedUnlessReadOnly", s.Name, s)
			}
		default:
			if s.LockedUnlessReadOnly {
				t.Errorf("%s reports lockedUnlessReadOnly without the option", s.Name)
			}
		}
	}
}

func TestLockUnlessReadOnlyGate(t *testing.T) {
	e := autoLockEnv(t)
	lockedByName(t, e, "auto") // the tools are known now
	// A read-only tool passes without any unlock.
	if res := e.call(ToolCallTool, map[string]any{"server": "auto", "tool": "read_status"}); res.IsError || text(res) != "status ok" {
		t.Errorf("call_tool(auto, read_status) = %q (error %v), want the answer", text(res), res.IsError)
	}
	// The schema check still comes before the gate: a call that cannot work
	// creates no request.
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "echo", "arguments": map[string]any{"nope": 1}}, CodeInvalidArguments)
	if open, err := e.store.ListRequests(t.Context(), true); err != nil || len(open) != 0 {
		t.Errorf("open requests after a refused call = %+v, %v, want none", open, err)
	}
	// Every other tool is locked and never reaches the server.
	before := e.spy.count()
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "echo", "arguments": map[string]any{"text": "x"}}, CodeLocked)
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}, CodeLocked)
	// A pattern wins over the hint.
	e.fails(ToolCallTool, map[string]any{"server": "mixed", "tool": "read_status"}, CodeLocked)
	if got := e.spy.count(); got != before {
		t.Errorf("%d locked calls reached the server", got-before)
	}
}

func TestLockUnlessReadOnlyFailsClosedWithoutToolList(t *testing.T) {
	e := autoLockEnv(t)
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "read_status"}, CodeLocked)
	if info, _ := e.sv.Info("auto"); info.Status != supervisor.StatusSleeping || info.ToolsKnown {
		t.Errorf("auto status = %q, tools known = %v, want sleeping and unknown (no wake before the gate)", info.Status, info.ToolsKnown)
	}
	// With the list known the same call passes.
	lockedByName(t, e, "auto")
	if res := e.call(ToolCallTool, map[string]any{"server": "auto", "tool": "read_status"}); res.IsError {
		t.Errorf("call_tool(auto, read_status) after list_tools failed: %s", text(res))
	}
}

func TestLockUnlessReadOnlyUnlock(t *testing.T) {
	e := autoLockEnv(t)
	ctx := t.Context()
	lockedByName(t, e, "auto")
	// A read-only tool is not locked: there is nothing to unlock.
	e.fails(ToolRequestUnlock, map[string]any{"server": "auto", "tool": "read_status", "minutes": 5}, CodeInvalidArguments)
	// A tool that is locked only by the option can be unlocked, for that tool only.
	var pending struct {
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "auto", "tool": "echo", "minutes": 5}, &pending)
	if _, err := e.unlock.Decide(ctx, pending.Unlock.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, map[string]any{"server": "auto", "tool": "echo", "arguments": map[string]any{"text": "hi"}}); res.IsError || text(res) != "hi" {
		t.Errorf("call_tool(auto, echo) in its window = %q (error %v), want the answer", text(res), res.IsError)
	}
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}, CodeLocked)
	// The window is bound to the bot: another bot is still locked.
	e.clientFor("beta").fails(ToolCallTool, map[string]any{"server": "auto", "tool": "echo", "arguments": map[string]any{"text": "hi"}}, CodeLocked)
}

// Without the option nothing changes: only the patterns lock, and a hint or
// its absence makes no difference. This is the behaviour of every existing
// installation.
func TestLockUnlessReadOnlyOffChangesNothing(t *testing.T) {
	e := newEnv(t, nil)
	got := lockedByName(t, e, "mail")
	for name, locked := range got {
		if want := name == "send_mail"; locked != want {
			t.Errorf("mail: %s locked = %v, want %v (only send_* is locked)", name, locked, want)
		}
	}
	var list listServersOut
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		if s.LockedUnlessReadOnly {
			t.Errorf("%s reports lockedUnlessReadOnly without the option", s.Name)
		}
	}
}

// A tool hidden from the bot does not exist for it, and the option does not
// change that: neither a list nor a request names it.
func TestLockUnlessReadOnlyKeepsHiddenToolsHidden(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"auto": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "denyTools": []string{"echo"},
			"unlock": map[string]any{"lockUnlessReadOnly": true}},
	})
	if _, ok := lockedByName(t, e, "auto")["echo"]; ok {
		t.Error("the denied tool echo is listed")
	}
	e.fails(ToolRequestUnlock, map[string]any{"server": "auto", "tool": "echo", "minutes": 5}, CodeUnknownTool)
	e.fails(ToolCallTool, map[string]any{"server": "auto", "tool": "echo", "arguments": map[string]any{"text": "x"}}, CodeUnknownTool)
}

// get_tool_schema on a server whose tools were not known reads the list it has
// just fetched: the answer says read_status is open and echo is locked.
func TestLockUnlessReadOnlySchemaWithFreshList(t *testing.T) {
	e := autoLockEnv(t)
	for tool, want := range map[string]bool{"read_status": false, "echo": true} {
		var schema struct {
			Locked bool `json:"locked"`
		}
		e.ok(ToolGetToolSchema, map[string]any{"server": "auto", "tool": tool}, &schema)
		if schema.Locked != want {
			t.Errorf("get_tool_schema(auto, %s).locked = %v, want %v", tool, schema.Locked, want)
		}
	}
}
