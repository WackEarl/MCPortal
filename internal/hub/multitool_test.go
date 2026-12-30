package hub

import (
	"slices"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

type listAnswer struct {
	Status  string      `json:"status"`
	Tools   []string    `json:"tools"`
	Tool    string      `json:"tool"`
	Message string      `json:"message"`
	Unlock  *unlockInfo `json:"unlock"`
}

// newListEnv has the server "ops", on which every tool but read_status can be
// unlocked and get_secret is hidden, and "single" with maxTools 1.
func newListEnv(t *testing.T) *env {
	t.Helper()
	cmd, args := fakemcp.StdioCommand()
	server := func(unlock map[string]any) map[string]any {
		return map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "denyTools": []string{"get_secret"}, "unlock": unlock}
	}
	locked := []string{"send_*", "echo", "get_secret"}
	return newEnv(t, map[string]any{
		"ops":    server(map[string]any{"tools": locked}),
		"single": server(map[string]any{"tools": locked, "maxTools": 1}),
	})
}

func askFor(server string, tools ...string) map[string]any {
	return map[string]any{"server": server, "minutes": 30, "tools": tools}
}

func TestMultiToolRequestUnlock(t *testing.T) {
	e := newListEnv(t)
	var pending listAnswer
	e.ok(ToolRequestUnlock, askFor("ops", "send_mail", "echo"), &pending)
	want := []string{"send_mail", "echo"}
	if pending.Status != "pending" || pending.Unlock == nil || pending.Unlock.Tool != "" || !slices.Equal(pending.Unlock.Tools, want) ||
		!strings.Contains(pending.Message, `tools "send_mail", "echo"`) {
		t.Fatalf("request_unlock = %+v (%+v), want one request with both names", pending, pending.Unlock)
	}
	call := map[string]any{"server": "ops", "tool": "echo", "arguments": map[string]any{"text": "x"}}
	// Every message about the open request names the list, never an empty tool.
	if msg := e.fails(ToolCallTool, call, CodeLocked); !strings.Contains(msg, `tools "send_mail", "echo"`) || strings.Contains(msg, `""`) {
		t.Errorf("call while the list is pending = %q", msg)
	}
	var other listAnswer
	e.ok(ToolRequestUnlock, map[string]any{"server": "ops", "minutes": 30, "tool": "echo"}, &other)
	if !strings.Contains(other.Message, `request for tools "send_mail", "echo" is already pending`) || !strings.Contains(other.Message, `so "echo" cannot`) {
		t.Errorf("request for one of the tools = %q, want the open list named", other.Message)
	}
	if _, err := e.unlock.Decide(t.Context(), pending.Unlock.RequestID, true, nil, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, call); res.IsError {
		t.Errorf("echo after the approval = %s", text(res))
	}
	if msg := e.clientFor("beta").fails(ToolCallTool, call, CodeLocked); msg == "" {
		t.Error("another bot got no answer")
	}
	var granted listAnswer
	e.ok(ToolRequestUnlock, askFor("ops", "echo", "send_mail"), &granted)
	if granted.Status != "granted" || !slices.Equal(granted.Tools, []string{"echo", "send_mail"}) || granted.Tool != "" {
		t.Errorf("request_unlock with open windows = %+v, want granted for the list", granted)
	}
}

func TestMultiToolListOfOneIsLikeTool(t *testing.T) {
	e := newListEnv(t)
	var got listAnswer
	e.ok(ToolRequestUnlock, askFor("single", "echo"), &got)
	if got.Unlock == nil || got.Unlock.Tool != "echo" || got.Unlock.Tools != nil || !strings.Contains(got.Message, `request for tool "echo"`) {
		t.Errorf("a list of one = %+v (%+v), want a request for the tool", got, got.Unlock)
	}
}

func TestMultiToolRequestUnlockRefused(t *testing.T) {
	e := newListEnv(t)
	e.ok(ToolListTools, map[string]any{"server": "ops"}, &struct{}{})
	long := strings.Repeat("x", 100_000)
	nine := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
	for name, tc := range map[string]struct {
		args map[string]any
		code Code
		want string
	}{
		"more than maxTools": {askFor("single", "echo", "send_mail"), CodeInvalidArguments, "between 1 and 1"},
		"nine":               {askFor("ops", nine...), CodeInvalidArguments, "between 1 and 8"},
		"empty":              {askFor("ops", []string{}...), CodeInvalidArguments, "between 1 and 8"},
		"pattern":            {askFor("ops", "echo", "send_*"), CodeInvalidArguments, "pattern"},
		"twice":              {askFor("ops", "echo", "echo"), CodeInvalidArguments, "twice"},
		"no tool name":       {askFor("ops", "echo", "a b"), CodeInvalidArguments, "no tool name"},
		"long name":          {askFor("ops", "echo", long), CodeInvalidArguments, "1 to 128 characters"},
		"hidden":             {askFor("ops", "echo", "get_secret"), CodeUnknownTool, "get_secret"},
		"unknown":            {askFor("ops", "echo", "send_nothing"), CodeUnknownTool, "send_nothing"},
		"not locked":         {askFor("ops", "echo", "read_status"), CodeInvalidArguments, `"read_status"`},
		"tool and tools":     {map[string]any{"server": "ops", "tool": "echo", "tools": []string{"echo", "send_mail"}}, CodeInvalidArguments, "not both"},
		"no text":            {map[string]any{"server": "ops", "tools": []any{1, 2}}, CodeInvalidArguments, ""},
	} {
		if name == "empty" {
			tc.args["tools"] = []string{}
		}
		if msg := e.fails(ToolRequestUnlock, tc.args, tc.code); !strings.Contains(msg, tc.want) || len(msg) > 2000 {
			t.Errorf("%s: %.300q, want it to contain %q", name, msg, tc.want)
		}
	}
	noRequests(t, e)
}
