package hub

import (
	"context"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// nameServers are servers whose tools are not known (they sleep) and whose
// lock a made-up name can match: a tool pattern (mail: send_*), an unlock rule
// (ruled: raw_*) and lockUnlessReadOnly (auto: everything).
func nameServers() map[string]any {
	cmd, args := fakemcp.StdioCommand()
	base := func(unlock map[string]any) map[string]any {
		return map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "unlock": unlock}
	}
	return map[string]any{
		"ruled": base(map[string]any{"rules": []any{map[string]any{
			"tools": []string{"raw_*"},
			"when":  []any{map[string]any{"arg": "/path", "notUnder": "/files"}},
		}}}),
		"auto": base(map[string]any{"lockUnlessReadOnly": true}),
	}
}

// badToolNames are names no tool can have (validToolName), made to look like
// what the lock of the server above matches: they start with prefix. The test
// hub takes bodies up to 1 MB, and control bytes grow to six bytes each in
// JSON.
func badToolNames(prefix string) map[string]string {
	return map[string]string{
		"900 KB of letters":       prefix + strings.Repeat("x", 900<<10),
		"150 KB of control bytes": prefix + strings.Repeat("\x00", 150<<10),
		"400 KB of multibyte":     prefix + strings.Repeat("ä", 200<<10),
		"one byte over the limit": prefix + strings.Repeat("y", maxTypedLen+1-len(prefix)),
		"a space":                 prefix + "mail now",
		"a slash":                 prefix + "../../x",
		"a quote":                 prefix + `"x`,
	}
}

// A name that cannot be a tool name is an unknown tool before the call limit,
// the secret scan and the gate, also while the tools of the server are not
// known: it creates no unlock request, wakes nothing and the answer stays short
// whatever the bot sends.
func TestCallToolWithAnImpossibleNameIsAnUnknownToolBeforeTheGate(t *testing.T) {
	e := newEnv(t, nameServers())
	for server, prefix := range map[string]string{"mail": "send_", "ruled": "raw_", "auto": ""} {
		if info, _ := e.sv.Info(server); info.Status != supervisor.StatusSleeping || info.ToolsKnown {
			t.Fatalf("%s: status %q, tools known %v, want sleeping and unknown", server, info.Status, info.ToolsKnown)
		}
		for name, tool := range badToolNames(prefix) {
			t.Run(server+"/"+name, func(t *testing.T) {
				before := e.spy.count()
				msg := e.fails(ToolCallTool, map[string]any{"server": server, "tool": tool, "arguments": map[string]any{"path": "/etc"}}, CodeUnknownTool)
				if n := len(msg); n > 800 {
					t.Errorf("message has %d bytes, want it short", n)
				}
				if len(tool) > maxTypedLen && !strings.Contains(msg, "…") {
					t.Errorf("message %.200q does not show that the name was cut", msg)
				}
				if n := e.spy.count(); n != before {
					t.Errorf("%d call(s) reached the server", n-before)
				}
			})
		}
		if info, _ := e.sv.Info(server); info.Status != supervisor.StatusSleeping {
			t.Errorf("%s was woken by calls to impossible names: %s", server, info.Status)
		}
	}
	// No request was made, not even a closed one: the name is not stored.
	all, err := e.store.ListRequests(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Errorf("%d unlock request(s) were made for impossible names: %+v", len(all), all)
	}
}

// With a request pending, every answer that names a tool (the pending ones
// included) stays short for a name no tool has, and the request stays the only
// one.
func TestPendingAnswersStayShortForAnImpossibleName(t *testing.T) {
	e := newEnv(t, nil)
	var pending map[string]any
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, &pending)
	if pending["status"] != "pending" {
		t.Fatalf("request_unlock = %v, want pending", pending)
	}
	for name, tool := range badToolNames("send_") {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				meta string
				code Code
			}{{ToolCallTool, CodeUnknownTool}, {ToolRequestUnlock, CodeInvalidArguments}, {ToolGetToolSchema, CodeUnknownTool}} {
				msg := e.fails(tc.meta, map[string]any{"server": "mail", "tool": tool}, tc.code)
				if n := len(msg); n > 800 {
					t.Errorf("%s: message has %d bytes, want it short", tc.meta, n)
				}
			}
		})
	}
	all, err := e.store.ListRequests(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Tool != "send_mail" {
		t.Errorf("requests = %+v, want only the one for send_mail", all)
	}
}

// A name at the limit is a possible tool name: it still reaches the gate (the
// operator can unlock it) and its pending answer stays short.
func TestNameAtTheLimitReachesTheGate(t *testing.T) {
	e := newEnv(t, nil)
	tool := "send_" + strings.Repeat("z", maxTypedLen-len("send_"))
	msg := e.fails(ToolCallTool, map[string]any{"server": "mail", "tool": tool}, CodeLocked)
	if !strings.Contains(msg, "pending") || strings.Contains(msg, "…") || len(msg) > 800 {
		t.Errorf("message = %q, want a short pending message without a cut", msg)
	}
	open, err := e.store.ListRequests(t.Context(), true)
	if err != nil || len(open) != 1 || open[0].Tool != tool {
		t.Errorf("requests = %+v (%v), want one for the name", open, err)
	}
}

// The gate quotes the name cut, whatever it is given.
func TestGateMessageCutsTheToolName(t *testing.T) {
	h := New(nil, Options{})
	_, te := h.gate(context.Background(), args{Server: "mail", Tool: strings.Repeat("x", 1<<20)})
	if te == nil || te.code != CodeLocked {
		t.Fatalf("gate = %v, want a locked error", te)
	}
	if n := len(te.msg); n > 400 || !strings.Contains(te.msg, "…") {
		t.Errorf("message has %d bytes: %.200q, want it short and cut", n, te.msg)
	}
}
