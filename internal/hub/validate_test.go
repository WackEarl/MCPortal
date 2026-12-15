package hub

import (
	"strings"
	"testing"
)

func TestCallToolChecksArgumentsAgainstInputSchema(t *testing.T) {
	e := newEnv(t, nil)
	ok := map[string]any{"server": "local", "tool": "echo", "arguments": map[string]any{"text": "hi"}}
	if res := e.call(ToolCallTool, ok); res.IsError || text(res) != "hi" {
		t.Fatalf("valid call = %q (error %v)", text(res), res.IsError)
	}
	for name, args := range map[string]any{
		"missing required": map[string]any{},
		"wrong type":       map[string]any{"text": 5},
		"extra property":   map[string]any{"text": "hi", "other": 1},
	} {
		msg := e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo", "arguments": args}, CodeInvalidArguments)
		if !strings.Contains(msg, "input schema") || !strings.Contains(msg, "get_tool_schema") {
			t.Errorf("%s: message %q does not name the schema and the next step", name, msg)
		}
	}
	// No arguments at all is an empty object: a tool with required fields refuses it.
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "echo"}, CodeInvalidArguments)
	// A tool without parameters accepts none and rejects stray ones.
	if res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "fail"}); !res.IsError || text(res) != "it failed" {
		t.Errorf("fail() = %q, want the upstream result", text(res))
	}
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "fail", "arguments": map[string]any{"a": 1}}, CodeInvalidArguments)
}

// An input schema that cannot be used never blocks a call.
func TestCallToolPassesUnusableSchema(t *testing.T) {
	e := newEnv(t, nil)
	res := e.call(ToolCallTool, map[string]any{"server": "local", "tool": "odd_schema", "arguments": map[string]any{"z": 1}})
	if res.IsError || !strings.HasPrefix(text(res), "odd ") {
		t.Errorf("odd_schema call = %q (error %v), want it passed through", text(res), res.IsError)
	}
}

// The schema check comes after the filter: a filtered tool is unknown, whatever
// the arguments are, so the check never says anything about a tool the bot may
// not see.
func TestSchemaCheckComesAfterFilter(t *testing.T) {
	e := newEnv(t, nil)
	e.fails(ToolCallTool, map[string]any{"server": "local", "tool": "get_secret", "arguments": map[string]any{"junk": 1}}, CodeUnknownTool)
	e.fails(ToolCallTool, map[string]any{"server": "filtered", "tool": "env", "arguments": map[string]any{"junk": 1}}, CodeUnknownTool)
}

// The schema check comes before the unlock gate: a call to a locked tool that
// does not fit the schema is refused as invalid, and it neither asks for an
// approval nor uses one up.
func TestSchemaCheckComesBeforeGate(t *testing.T) {
	e := newEnv(t, nil)
	ctx := t.Context()
	// The schema is only known once the server has been up (a sleeping server
	// with unknown tools is not woken before the gate).
	var woke map[string]any
	e.ok(ToolWakeServer, map[string]any{"server": "mail"}, &woke)
	bad := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": 5}}
	good := map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops"}}

	// A locked tool with bad arguments: the schema answer, no request opened.
	msg := e.fails(ToolCallTool, bad, CodeInvalidArguments)
	if !strings.Contains(msg, "input schema") {
		t.Errorf("locked call with bad arguments = %q, want the schema answer", msg)
	}

	// The operator approves the single call that does fit.
	u := lockedDetail(t, e.call(ToolCallTool, good))
	if _, err := e.unlock.Decide(ctx, u.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// A call that does not fit the schema does not use the approval up.
	e.fails(ToolCallTool, bad, CodeInvalidArguments)
	e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_mail", "arguments": map[string]any{"to": "ops", "extra": 1}}, CodeInvalidArguments)
	if res := e.call(ToolCallTool, good); res.IsError || text(res) != "sent to ops" {
		t.Fatalf("approved call after refused ones = %q (error %v), want it to go through", text(res), res.IsError)
	}
	e.fails(ToolCallTool, good, CodeLocked) // now used up
}
