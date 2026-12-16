package hub

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/ratelimit"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// ruleServers: raw_args is locked for every path outside /files and for
// nothing else; the other tools are open.
func ruleServers() map[string]any {
	cmd, args := fakemcp.StdioCommand()
	rules := []any{map[string]any{
		"tools": []string{"raw_args"},
		"when":  []any{map[string]any{"arg": "/path", "notUnder": "/files"}},
	}}
	base := func(extra map[string]any) map[string]any {
		m := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"unlock": map[string]any{"rules": rules}}
		maps.Copy(m, extra)
		return m
	}
	return map[string]any{
		"files": base(nil),
		// The same with a call limit and with a secret scan that blocks.
		"filesrate": base(map[string]any{"rateLimit": map[string]any{"raw_args": map[string]any{"calls": 2, "perMinutes": 60}}}),
		"filesscan": base(map[string]any{"secretScan": "block"}),
		// raw_args is hidden from the bots.
		"fileshidden": base(map[string]any{"denyTools": []string{"raw_args"}}),
		// The rule and a pattern that lock echo for every call.
		"filesmixed": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
			"unlock": map[string]any{"tools": []string{"echo"}, "rules": rules}},
	}
}

func rawCall(server string, arguments map[string]any) map[string]any {
	return map[string]any{"server": server, "tool": "raw_args", "arguments": arguments}
}

func openRequests(t *testing.T, e *env) int {
	t.Helper()
	open, err := e.store.ListRequests(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	return len(open)
}

func TestRuleLocksOnlyTheCallsItMatches(t *testing.T) {
	e := newEnv(t, ruleServers())
	// A path inside /files runs without any unlock or request.
	if res := e.call(ToolCallTool, rawCall("files", map[string]any{"path": "/files/a/b.txt"})); res.IsError || text(res) != `{"path":"/files/a/b.txt"}` {
		t.Fatalf("a call inside /files = %q (error %v), want it to run", text(res), res.IsError)
	}
	if n := openRequests(t, e); n != 0 {
		t.Fatalf("%d requests after an allowed call, want none", n)
	}
	// A tool without a rule is not touched.
	if res := e.call(ToolCallTool, echoCall("files", "hi")); res.IsError || text(res) != "hi" {
		t.Fatalf("echo = %q (error %v)", text(res), res.IsError)
	}
	before := e.spy.count()
	const outside = "/srv/s3cret-dir/x"
	msg := e.fails(ToolCallTool, rawCall("files", map[string]any{"path": outside}), CodeLocked)
	if strings.Contains(msg, "s3cret") {
		t.Errorf("the message repeats an argument value: %q", msg)
	}
	if !strings.Contains(msg, "because of its arguments") {
		t.Errorf("the message does not say why the call is locked: %q", msg)
	}
	if got := e.spy.count(); got != before {
		t.Errorf("the locked call reached the server")
	}
	// One request, for exactly this call: the arguments are the approved ones.
	open, err := e.store.ListRequests(t.Context(), true)
	if err != nil || len(open) != 1 || open[0].Tool != "raw_args" || open[0].Minutes != 0 || open[0].Arguments != `{"path":"`+outside+`"}` {
		t.Fatalf("open requests = %+v, %v, want one single-call request for the arguments", open, err)
	}
}

func TestRuleSingleCallApprovalIsBoundToTheArguments(t *testing.T) {
	e := newEnv(t, ruleServers())
	call := rawCall("files", map[string]any{"path": "/etc/hosts"})
	e.fails(ToolCallTool, call, CodeLocked)
	open, _ := e.store.ListRequests(t.Context(), true)
	if len(open) != 1 {
		t.Fatalf("open = %+v", open)
	}
	if _, err := e.unlock.Decide(t.Context(), open[0].ID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	// Other arguments do not ride on the approval.
	e.fails(ToolCallTool, rawCall("files", map[string]any{"path": "/etc/shadow"}), CodeLocked)
	// The approved call runs once.
	if res := e.call(ToolCallTool, call); res.IsError {
		t.Fatalf("approved call: %s", text(res))
	}
	e.fails(ToolCallTool, call, CodeLocked)
}

// Every way to write a path outside /files in a way that a lexical or a naive
// check would read as inside is locked.
func TestRuleCannotBeBypassedByPathSpelling(t *testing.T) {
	e := newEnv(t, ruleServers())
	for _, p := range []string{
		"/files/../etc/passwd", "/files/a/../../etc", "/files/%2e%2e/etc", "/files/..%2fetc", "/files/..\\etc",
		"files/a", "./files/a", "../files/a", "~/files", "file:///files/a", "/files/a\x00/../../etc", "/FILES/a", "",
		"//etc/passwd", "/filesystem/x", "/files\n/x",
	} {
		e.fails(ToolCallTool, rawCall("files", map[string]any{"path": p}), CodeLocked)
	}
	// A path that is not a string, missing, null, or on the wrong key.
	for name, a := range map[string]map[string]any{
		"number": {"path": 1}, "array": {"path": []string{"/files/a"}}, "object": {"path": map[string]any{"x": "/files/a"}},
		"null": {"path": nil}, "missing": {}, "other key": {"file": "/files/a"},
	} {
		if res := e.call(ToolCallTool, rawCall("files", a)); !res.IsError {
			t.Errorf("%s: the call ran, want it locked", name)
		}
	}
	// A key that differs only in case is ambiguous for a Go server: refused.
	e.fails(ToolCallTool, map[string]any{"server": "files", "tool": "raw_args",
		"arguments": json.RawMessage(`{"path":"/files/a","Path":"/etc/passwd"}`)}, CodeInvalidArguments)
	e.fails(ToolCallTool, map[string]any{"server": "files", "tool": "raw_args",
		"arguments": json.RawMessage(`{"path":"/files/a","path":"/etc/passwd"}`)}, CodeInvalidArguments)
	if n := openRequests(t, e); n != 1 {
		// The locked calls share one pending request at a time (one per bot and
		// server); the refused ambiguous ones create none.
		t.Errorf("open requests = %d, want 1", n)
	}
}

func TestRuleTimeWindow(t *testing.T) {
	e := newEnv(t, ruleServers())
	// The tool is only locked for some calls, but a window can be requested for it.
	var pending struct {
		Unlock unlockInfo `json:"unlock"`
	}
	e.ok(ToolRequestUnlock, map[string]any{"server": "files", "tool": "raw_args", "minutes": 5}, &pending)
	// A tool without a rule has nothing to unlock.
	e.fails(ToolRequestUnlock, map[string]any{"server": "files", "tool": "echo", "minutes": 5}, CodeInvalidArguments)
	if _, err := e.unlock.Decide(t.Context(), pending.Unlock.RequestID, true, nil, "cli", "operator"); err != nil {
		t.Fatal(err)
	}
	if res := e.call(ToolCallTool, rawCall("files", map[string]any{"path": "/etc/hosts"})); res.IsError {
		t.Fatalf("a call in its window: %s", text(res))
	}
	// The window is for the tool and the bot.
	e.clientFor("beta").fails(ToolCallTool, rawCall("files", map[string]any{"path": "/etc/hosts"}), CodeLocked)
}

func TestRuleListings(t *testing.T) {
	e := newEnv(t, ruleServers())
	var tools toolsOut
	e.ok(ToolListTools, map[string]any{"server": "files"}, &tools)
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "raw_args":
			if tool.Locked || len(tool.LockedWhen) != 1 || tool.LockedWhen[0] != `argument /path is not under ["/files"]` {
				t.Errorf("raw_args = locked %v, lockedWhen %q", tool.Locked, tool.LockedWhen)
			}
		default:
			if tool.Locked || len(tool.LockedWhen) != 0 {
				t.Errorf("%s = locked %v, lockedWhen %q, want neither", tool.Name, tool.Locked, tool.LockedWhen)
			}
		}
	}
	var schema map[string]any
	e.ok(ToolGetToolSchema, map[string]any{"server": "files", "tool": "raw_args"}, &schema)
	if w, _ := schema["lockedWhen"].([]any); len(w) != 1 || schema["locked"] != false {
		t.Errorf("get_tool_schema = locked %v, lockedWhen %v", schema["locked"], schema["lockedWhen"])
	}
	var echoSchema map[string]any
	e.ok(ToolGetToolSchema, map[string]any{"server": "files", "tool": "echo"}, &echoSchema)
	if _, ok := echoSchema["lockedWhen"]; ok {
		t.Error("get_tool_schema names lockedWhen for a tool without a rule")
	}
	var list listServersOut
	e.ok(ToolListServers, nil, &list)
	for _, s := range list.Servers {
		switch s.Name {
		case "files":
			if !s.Locked || len(s.LockedTools) != 0 || len(s.ArgumentLockedTools) != 1 || s.ArgumentLockedTools[0] != "raw_args" {
				t.Errorf("files = %+v, want locked with argumentLockedTools [raw_args] and no lockedTools", s)
			}
		case "fileshidden":
			if len(s.ArgumentLockedTools) != 0 {
				t.Errorf("fileshidden names %q: a tool hidden from the bot is named", s.ArgumentLockedTools)
			}
		}
	}
}

// A rule never opens a tool that "tools" locks, and "tools" does not change
// what a rule locks.
func TestRuleAddsToToolsAndNeverOpens(t *testing.T) {
	e := newEnv(t, ruleServers())
	e.fails(ToolCallTool, echoCall("filesmixed", "hi"), CodeLocked)
	e.fails(ToolCallTool, rawCall("filesmixed", map[string]any{"path": "/etc"}), CodeLocked)
	if res := e.call(ToolCallTool, rawCall("filesmixed", map[string]any{"path": "/files/x"})); res.IsError {
		t.Errorf("call inside /files on a server that also locks echo: %s", text(res))
	}
	var tools toolsOut
	e.ok(ToolListTools, map[string]any{"server": "filesmixed"}, &tools)
	for _, tool := range tools.Tools {
		if tool.Name == "echo" && (!tool.Locked || len(tool.LockedWhen) != 0) {
			t.Errorf("echo = locked %v, lockedWhen %q, want locked and no rule text", tool.Locked, tool.LockedWhen)
		}
	}
}

func TestRuleHiddenToolStaysHidden(t *testing.T) {
	e := newEnv(t, ruleServers())
	e.fails(ToolCallTool, rawCall("fileshidden", map[string]any{"path": "/etc"}), CodeUnknownTool)
	e.fails(ToolRequestUnlock, map[string]any{"server": "fileshidden", "tool": "raw_args", "minutes": 5}, CodeUnknownTool)
}

// Without a known tool list a rule still decides: it works on the tool's name
// and the arguments, so the gate is in front of the wake.
func TestRuleGateIsBeforeTheWake(t *testing.T) {
	e := newEnv(t, ruleServers())
	e.fails(ToolCallTool, rawCall("files", map[string]any{"path": "/etc"}), CodeLocked)
	if info, _ := e.sv.Info("files"); info.Status != supervisor.StatusSleeping {
		t.Errorf("status after a locked call = %q, want sleeping (no wake before the gate)", info.Status)
	}
}

// A call that a rule locks uses up neither a call of the limit nor an approval
// of another call, and the scan and the schema check come first.
func TestRuleOrderWithLimitAndScan(t *testing.T) {
	e := newEnv(t, ruleServers())
	fc := clock.NewFake(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
	e.hub.limits = ratelimit.New(fc.Now)
	// Locked calls over and over: none counts against the limit of 2.
	for range 5 {
		e.fails(ToolCallTool, rawCall("filesrate", map[string]any{"path": "/etc/hosts"}), CodeLocked)
	}
	for i := range 2 {
		if res := e.call(ToolCallTool, rawCall("filesrate", map[string]any{"path": "/files/ok"})); res.IsError {
			t.Fatalf("call %d inside /files: %s", i+1, text(res))
		}
	}
	e.fails(ToolCallTool, rawCall("filesrate", map[string]any{"path": "/files/ok"}), CodeRateLimited)
	// Over the limit comes before the gate: no request for a call that cannot run.
	open := openRequests(t, e)
	e.fails(ToolCallTool, rawCall("filesrate", map[string]any{"path": "/etc/hosts"}), CodeRateLimited)
	if n := openRequests(t, e); n != open {
		t.Errorf("a call over the limit created an unlock request")
	}

	// A secret in the arguments is refused before the gate: no request, and the
	// request never holds it.
	before := openRequests(t, e)
	e.fails(ToolCallTool, rawCall("filesscan", map[string]any{"path": "/etc/hosts", "key": awsKeyID}), CodeSecretDetected)
	if n := openRequests(t, e); n != before {
		t.Errorf("a call with a secret created an unlock request")
	}
}

func TestRuleConfigMethods(t *testing.T) {
	e := newEnv(t, ruleServers())
	info, err := e.sv.Info("files")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Config.HasRules("raw_args") || info.Config.HasRules("echo") || info.Config.RuleLocks("raw_args", []byte(`{"path":"/files/a"}`)) != 0 ||
		info.Config.RuleLocks("raw_args", []byte(`{"path":"/etc"}`)) != 1 {
		t.Error("config methods disagree with the rule")
	}
}

// A key that differs only in case is the argument for a Go server: with
// ifMissing "pass" it must not count as a missing one.
func TestRuleKeyInAnotherCaseIsNotMissing(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{"filespass": map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(),
		"unlock": map[string]any{"rules": []any{map[string]any{
			"tools": []string{"raw_args"},
			"when":  []any{map[string]any{"arg": "/path", "notUnder": "/files", "ifMissing": "pass"}},
		}}}}})
	for _, a := range []string{`{"PATH":"/etc/passwd"}`, `{"Path":"/etc/passwd"}`} {
		e.fails(ToolCallTool, map[string]any{"server": "filespass", "tool": "raw_args", "arguments": json.RawMessage(a)}, CodeLocked)
	}
	// Without the argument the rule does not apply (that is what "pass" says).
	if res := e.call(ToolCallTool, rawCall("filespass", map[string]any{"other": 1})); res.IsError {
		t.Errorf("a call without the argument: %s", text(res))
	}
}
