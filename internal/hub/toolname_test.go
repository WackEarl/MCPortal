package hub

import (
	"context"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// longToolNames are names longer than any tool name can be (maxTypedLen, the
// limit of validToolName), made to look like what the lock of the servers above
// matches: they start with prefix. The test hub takes bodies up to 1 MB, and
// control bytes grow to six bytes each in JSON.
func longToolNames(prefix string) map[string]string {
	return map[string]string{
		"900 KB of letters":       prefix + strings.Repeat("x", 900<<10),
		"150 KB of control bytes": prefix + strings.Repeat("\x00", 150<<10),
		"400 KB of multibyte":     prefix + strings.Repeat("ä", 200<<10),
		"one byte over the limit": prefix + strings.Repeat("y", maxTypedLen+1-len(prefix)),
	}
}

// oddToolNames are short names with characters that few tools use (and that
// request_unlock does not accept). They are no reason to refuse a call: the
// server may have such a tool.
func oddToolNames(prefix string) map[string]string {
	return map[string]string{
		"a space": prefix + "mail now",
		"a slash": prefix + "../../x",
		"a quote": prefix + `"x`,
		"a colon": prefix + "foo:bar",
		"a tab":   prefix + "a\tb",
	}
}

// A name longer than a tool name can be is an unknown tool before the call
// limit, the secret scan and the gate, also while the tools of the server are
// not known: it creates no unlock request, wakes nothing and the answer stays
// short whatever the bot sends.
func TestCallToolWithAnOverlongNameIsAnUnknownToolBeforeTheGate(t *testing.T) {
	e := newEnv(t, nameServers())
	for server, prefix := range map[string]string{"mail": "send_", "ruled": "raw_", "auto": ""} {
		if info, _ := e.sv.Info(server); info.Status != supervisor.StatusSleeping || info.ToolsKnown {
			t.Fatalf("%s: status %q, tools known %v, want sleeping and unknown", server, info.Status, info.ToolsKnown)
		}
		for name, tool := range longToolNames(prefix) {
			t.Run(server+"/"+name, func(t *testing.T) {
				before := e.spy.count()
				msg := e.fails(ToolCallTool, map[string]any{"server": server, "tool": tool, "arguments": map[string]any{"path": "/etc"}}, CodeUnknownTool)
				if n := len(msg); n > 800 {
					t.Errorf("message has %d bytes, want it short", n)
				}
				if !strings.Contains(msg, "…") {
					t.Errorf("message %.200q does not show that the name was cut", msg)
				}
				if n := e.spy.count(); n != before {
					t.Errorf("%d call(s) reached the server", n-before)
				}
			})
		}
		if info, _ := e.sv.Info(server); info.Status != supervisor.StatusSleeping {
			t.Errorf("%s was woken by calls to overlong names: %s", server, info.Status)
		}
	}
	// No request was made, not even a closed one: the name is not stored.
	all, err := e.store.ListRequests(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Errorf("%d unlock request(s) were made for overlong names: %+v", len(all), all)
	}
}

// A pinned server is woken to read its tool list before a call is decided, but
// not for a name that no tool has: the length is checked first, so the server
// sleeps on, nothing is sent and the answer stays short.
func TestOverlongNameOnAPinnedServerWakesNothing(t *testing.T) {
	pe := newPinEnv(t, map[string]any{"mail": map[string]any{"command": "x", "pinTools": true}},
		map[string][]*mcp.Tool{"mail": {pinTool("send", "Send.", false)}})
	for name, tool := range longToolNames("send_") {
		t.Run(name, func(t *testing.T) {
			msg := pe.fails(ToolCallTool, map[string]any{"server": "mail", "tool": tool, "arguments": map[string]any{"text": "x"}}, CodeUnknownTool)
			if n := len(msg); n > 800 || !strings.Contains(msg, "…") {
				t.Errorf("message has %d bytes: %.200q, want it short and cut", n, msg)
			}
			info, err := pe.sv.Info("mail")
			if err != nil {
				t.Fatal(err)
			}
			if info.Status != supervisor.StatusSleeping || info.ToolsKnown {
				t.Errorf("status %q, tools known %v, want the server asleep and its tools unread", info.Status, info.ToolsKnown)
			}
			if got := pe.calls.get(); len(got) != 0 {
				t.Errorf("the server received %v", got)
			}
		})
	}
	// A name that is short is still checked against the list, which is read
	// (and wakes the server) for it.
	pe.fails(ToolCallTool, map[string]any{"server": "mail", "tool": "send_x", "arguments": map[string]any{"text": "x"}}, CodeUnknownTool)
	if info, _ := pe.sv.Info("mail"); !info.ToolsKnown {
		t.Error("a short unknown name did not read the tool list of the pinned server")
	}
}

// A short name with other characters goes on as it did before the check: it
// reaches the gate while the server's tools are not known (pattern, rule and
// lockUnlessReadOnly), or the server itself, and the answer stays short. The
// operator can be asked about it, but at most 128 bytes are stored.
func TestCallToolWithAnOddButShortNameGoesOn(t *testing.T) {
	e := newEnv(t, nameServers())
	for server, prefix := range map[string]string{"mail": "send_", "ruled": "raw_", "auto": ""} {
		for name, tool := range oddToolNames(prefix) {
			t.Run(server+"/"+name, func(t *testing.T) {
				msg := e.fails(ToolCallTool, map[string]any{"server": server, "tool": tool, "arguments": map[string]any{"path": "/etc"}}, CodeLocked)
				if n := len(msg); n > 800 {
					t.Errorf("message has %d bytes, want it short", n)
				}
			})
		}
	}
	open, err := e.store.ListRequests(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) == 0 {
		t.Error("no unlock request was made for a locked name")
	}
	for _, r := range open {
		if len(r.Tool) > maxTypedLen {
			t.Errorf("request stores a name of %d bytes", len(r.Tool))
		}
	}

	// A server without a lock is asked, as before: the call reaches it (a fresh
	// hub for each name, as the first call wakes the server and teaches the hub
	// its tools).
	for name, tool := range oddToolNames("") {
		t.Run("local/"+name, func(t *testing.T) {
			le := newEnv(t, nil)
			res := le.call(ToolCallTool, map[string]any{"server": "local", "tool": tool})
			if n := le.spy.count(); n != 1 {
				t.Errorf("%d calls reached the server, want 1", n)
			}
			if info, _ := le.sv.Info("local"); info.Status == supervisor.StatusSleeping {
				t.Errorf("the call did not reach the server (answer: %.200q)", text(res))
			}
		})
	}
}

// With a request pending, every answer that names a tool (the pending ones
// included) stays short for a name no tool has, and the request stays the only
// one.
func TestPendingAnswersStayShortForAnOverlongName(t *testing.T) {
	e := newEnv(t, nil)
	var pending map[string]any
	e.ok(ToolRequestUnlock, map[string]any{"server": "mail", "tool": "send_mail", "minutes": 5}, &pending)
	if pending["status"] != "pending" {
		t.Fatalf("request_unlock = %v, want pending", pending)
	}
	for name, tool := range longToolNames("send_") {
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
	_, te := h.gate(context.Background(), args{Server: "mail", Tool: strings.Repeat("x", 1<<20)}, false)
	if te == nil || te.code != CodeLocked {
		t.Fatalf("gate = %v, want a locked error", te)
	}
	if n := len(te.msg); n > 400 || !strings.Contains(te.msg, "…") {
		t.Errorf("message has %d bytes: %.200q, want it short and cut", n, te.msg)
	}
}

// The error for a withheld result quotes the name cut too: a server may list
// a tool whose name is longer than 128 bytes, and the bot may call it.
func TestWithheldResultMessageCutsTheToolName(t *testing.T) {
	h := New(nil, Options{})
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: ghToken}}}
	out := h.guardResult(context.Background(), supervisor.Info{}, args{Server: "mail", Tool: strings.Repeat("x", 1<<20)}, res, config.ScanBlock)
	if out == nil || !out.IsError {
		t.Fatalf("result = %+v, want the withheld-result error", out)
	}
	msg := text(out)
	if !strings.HasPrefix(msg, string(CodeSecretDetected)+": ") || strings.Contains(msg, ghToken) {
		t.Fatalf("message = %.200q", msg)
	}
	if n := len(msg); n > 400 || !strings.Contains(msg, "…") {
		t.Errorf("message has %d bytes: %.200q, want it short and cut", n, msg)
	}
}
