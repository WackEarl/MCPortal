package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// The values are put together here, so that no secret scanner of a repository
// host takes the test file for a leak.
var (
	ghToken  = "gh" + "p_" + strings.Repeat("a1", 18)
	awsKeyID = "AK" + "IA" + strings.Repeat("Q", 16)
)

type secretRecorder struct {
	mu  sync.Mutex
	got []SecretEvent
}

func (r *secretRecorder) on(_ context.Context, ev SecretEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, ev)
}

func (r *secretRecorder) events() []SecretEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]SecretEvent(nil), r.got...)
}

func secretServers() map[string]any {
	cmd, args := fakemcp.StdioCommand()
	base := func(extra map[string]any) map[string]any {
		m := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()}
		maps.Copy(m, extra)
		return m
	}
	return map[string]any{
		"swarn":  base(map[string]any{"secretScan": true}),
		"sblock": base(map[string]any{"secretScan": "block"}),
		// Block only what goes to the server / only what comes back.
		"sargs": base(map[string]any{"secretScan": map[string]any{"arguments": "block"}}),
		"sres":  base(map[string]any{"secretScan": map[string]any{"results": "block"}}),
		// Locked and limited: a refused call must use up neither.
		"slocked": base(map[string]any{"secretScan": "block", "unlock": map[string]any{"tools": []string{"send_*"}},
			"rateLimit": map[string]any{"send_mail": map[string]any{"calls": 1, "perMinutes": 60}}}),
		"shidden": base(map[string]any{"secretScan": "block", "denyTools": []string{"get_secret"}}),
		"splain":  base(nil),
	}
}

// secretEnv is newEnv with the servers above, a recorder for the findings and
// a log that can be read.
func secretEnv(t *testing.T) (*env, *secretRecorder, *bytes.Buffer) {
	t.Helper()
	e := newEnv(t, secretServers())
	rec := &secretRecorder{}
	logs := &bytes.Buffer{}
	e.hub.opts.OnSecret = rec.on
	e.hub.log = slog.New(slog.NewTextHandler(syncWriter{logs}, nil))
	return e, rec, logs
}

type syncWriter struct{ b *bytes.Buffer }

var logMu sync.Mutex

func (w syncWriter) Write(p []byte) (int, error) {
	logMu.Lock()
	defer logMu.Unlock()
	return w.b.Write(p)
}

func logText(b *bytes.Buffer) string {
	logMu.Lock()
	defer logMu.Unlock()
	return b.String()
}

// noValue fails if s carries any part of the secrets of the tests.
func noValue(t *testing.T, what, s string) {
	t.Helper()
	for _, v := range []string{ghToken, awsKeyID, ghToken[:12], awsKeyID[:10]} {
		if strings.Contains(s, v) {
			t.Errorf("%s repeats a secret value: %q", what, s)
		}
	}
}

func TestSecretScanWarnLetsTheCallPassAndReports(t *testing.T) {
	e, rec, logs := secretEnv(t)
	res := e.call(ToolCallTool, echoCall("swarn", "token "+ghToken))
	if res.IsError || !strings.Contains(text(res), ghToken) {
		t.Fatalf("a warning must not change the call: error %v, text %q", res.IsError, text(res))
	}
	got := rec.events()
	if len(got) != 2 {
		t.Fatalf("events = %+v, want one for the arguments and one for the result", got)
	}
	args, result := got[0], got[1]
	if args.Direction != DirectionArguments || result.Direction != DirectionResult {
		t.Errorf("directions = %q, %q, want arguments then result", args.Direction, result.Direction)
	}
	for _, ev := range got {
		if ev.Block || ev.Bot != "alpha" || ev.Server != "swarn" || ev.Tool != "echo" || ev.Count == 0 {
			t.Errorf("event %+v: want a warning of bot alpha for echo of swarn", ev)
		}
		if ev.Findings[0].Kind != "github-token" {
			t.Errorf("kind = %q, want github-token", ev.Findings[0].Kind)
		}
	}
	if p := args.Findings[0].Path; p != "arguments.text" {
		t.Errorf("argument position = %q, want arguments.text", p)
	}
	if args.Findings[0].Offset != len("token ") {
		t.Errorf("offset = %d, want %d", args.Findings[0].Offset, len("token "))
	}
	if !strings.HasPrefix(result.Findings[0].Path, "result.") {
		t.Errorf("result position = %q, want it under result", result.Findings[0].Path)
	}
	noValue(t, "an event", fmt.Sprintf("%+v", got))
	noValue(t, "the log", logText(logs))
	if !strings.Contains(logText(logs), "github-token") {
		t.Errorf("the log does not name the kind: %s", logText(logs))
	}
}

// wake lists the tools of the servers, which starts them: the hub checks the
// schema and names the tool only for a server whose tools it knows.
func (e *env) wake(servers ...string) {
	e.t.Helper()
	for _, s := range servers {
		e.call(ToolListTools, map[string]any{"server": s})
	}
}

func TestSecretScanCleanCallsAreNotReported(t *testing.T) {
	e, rec, _ := secretEnv(t)
	for _, srv := range []string{"swarn", "sblock"} {
		if res := e.call(ToolCallTool, echoCall(srv, "hello, nothing to see")); res.IsError || text(res) != "hello, nothing to see" {
			t.Fatalf("%s: clean call = %q (error %v)", srv, text(res), res.IsError)
		}
	}
	// A call without arguments has nothing to scan.
	if res := e.call(ToolCallTool, map[string]any{"server": "sblock", "tool": "ids"}); res.IsError {
		t.Fatalf("call without arguments: %s", text(res))
	}
	if got := rec.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}

func TestSecretScanBlockRefusesArgumentsBeforeTheCallIsSent(t *testing.T) {
	e, rec, logs := secretEnv(t)
	before := e.spy.count()
	p := payloadOf(t, e, echoCall("sblock", "key "+awsKeyID))
	if p.Code != CodeSecretDetected {
		t.Fatalf("code = %q (%s), want %q", p.Code, p.Message, CodeSecretDetected)
	}
	noValue(t, "the message", p.Message)
	for _, want := range []string{"aws-access-key-id at arguments.text", "not sent"} {
		if !strings.Contains(p.Message, want) {
			t.Errorf("message %q lacks %q", p.Message, want)
		}
	}
	if n := e.spy.count() - before; n != 0 {
		t.Errorf("%d calls reached the server, want none", n)
	}
	got := rec.events()
	if len(got) != 1 || !got[0].Block || got[0].Direction != DirectionArguments {
		t.Errorf("events = %+v, want one blocking event for the arguments", got)
	}
	noValue(t, "the log", logText(logs))
	// The text form carries the code like every other error.
	e.fails(ToolCallTool, echoCall("sblock", awsKeyID), CodeSecretDetected)
}

// Before the server has been up the tool is named if it is a plain name.
func TestSecretScanNamesAPlainToolBeforeTheServerWasUp(t *testing.T) {
	e, rec, _ := secretEnv(t)
	e.fails(ToolCallTool, echoCall("sblock", ghToken), CodeSecretDetected)
	if got := rec.events(); len(got) != 1 || got[0].Tool != "echo" {
		t.Errorf("events = %+v, want one for echo", got)
	}
}

// Only the direction that is set blocks.
func TestSecretScanDirectionsAreIndependent(t *testing.T) {
	e, rec, _ := secretEnv(t)
	// Arguments blocked, results not scanned.
	e.fails(ToolCallTool, echoCall("sargs", ghToken), CodeSecretDetected)
	// Results blocked: the arguments pass (nothing scans them), the echo
	// comes back with the secret and is withheld.
	before := e.spy.count()
	p := payloadOf(t, e, echoCall("sres", "x "+ghToken))
	if p.Code != CodeSecretDetected {
		t.Fatalf("code = %q (%s), want %q", p.Code, p.Message, CodeSecretDetected)
	}
	if e.spy.count()-before != 1 {
		t.Error("the call did not reach the server (a result cannot be withheld before it ran)")
	}
	noValue(t, "the message", p.Message)
	for _, want := range []string{"github-token", "withheld", "already run"} {
		if !strings.Contains(p.Message, want) {
			t.Errorf("message %q lacks %q", p.Message, want)
		}
	}
	got := rec.events()
	if len(got) != 2 || got[0].Direction != DirectionArguments || got[1].Direction != DirectionResult || !got[1].Block {
		t.Errorf("events = %+v", got)
	}
	// Results are scanned even when the arguments carry nothing.
	if res := e.call(ToolCallTool, echoCall("sres", "plain")); res.IsError || text(res) != "plain" {
		t.Errorf("clean call on sres = %q (error %v)", text(res), res.IsError)
	}
	// A server without secretScan is not touched at all.
	if res := e.call(ToolCallTool, echoCall("splain", ghToken)); res.IsError || !strings.Contains(text(res), ghToken) {
		t.Errorf("unscanned server: %q (error %v), want the call to pass", text(res), res.IsError)
	}
	if n := len(rec.events()); n != 2 {
		t.Errorf("events = %d after clean and unscanned calls, want still 2", n)
	}
}

// A secret in the structured result, in a key, and written with escapes is
// found too.
func TestSecretScanSeesStructuredResultsKeysAndEscapes(t *testing.T) {
	e, _, _ := secretEnv(t)
	var esc strings.Builder
	for _, r := range ghToken {
		fmt.Fprintf(&esc, `\u%04x`, r)
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(`{"server":"sblock","tool":"raw_args","arguments":{"deep":[{"`+esc.String()+`":1}]}}`), &in); err != nil {
		t.Fatal(err)
	}
	p := payloadOf(t, e, in)
	if p.Code != CodeSecretDetected || !strings.Contains(p.Message, "arguments.deep[0].?") {
		t.Errorf("escaped key: code %q, message %q, want a secret at arguments.deep[0].?", p.Code, p.Message)
	}
	noValue(t, "the message", p.Message)
	in["arguments"] = map[string]any{"a": map[string]any{"b": []any{1, "x", "tok " + ghToken}}}
	p = payloadOf(t, e, in)
	if !strings.Contains(p.Message, "arguments.a.b[2]") {
		t.Errorf("message %q lacks the position arguments.a.b[2]", p.Message)
	}
}

// The tool name goes to a server whose tools are not known unchecked: it is
// scanned like an argument.
func TestSecretScanSeesTheToolName(t *testing.T) {
	e, rec, _ := secretEnv(t)
	// The server has not been up: its tools are not known, so the name is not
	// checked against a list.
	p := payloadOf(t, e, map[string]any{"server": "sblock", "tool": ghToken})
	if p.Code != CodeSecretDetected {
		t.Fatalf("code = %q (%s), want %q", p.Code, p.Message, CodeSecretDetected)
	}
	noValue(t, "the message", p.Message)
	if got := rec.events(); len(got) != 1 || got[0].Tool != "" || got[0].Findings[0].Path != "tool" {
		t.Errorf("events = %+v, want one at position \"tool\" that does not name the tool", got)
	}
}

// The order of the gates: a refused call uses no unlock request, no approval
// and no call of the limit, and a tool the bot may not see is not revealed.
func TestSecretScanComesBeforeLimitAndGateAndAfterFilterAndSchema(t *testing.T) {
	e, _, _ := secretEnv(t)
	e.wake("sblock", "shidden", "slocked")

	// Locked and limited tool: the refusal is secret_detected, not locked, and
	// creates no request.
	e.fails(ToolCallTool, map[string]any{"server": "slocked", "tool": "send_mail", "arguments": map[string]any{"to": ghToken}}, CodeSecretDetected)
	reqs, err := e.store.ListRequests(t.Context(), false)
	if err != nil || len(reqs) != 0 {
		t.Fatalf("unlock requests = %v (%v), want none: the secret must not land in a request", reqs, err)
	}
	// It used no call of the limit (one per hour): the clean call is the first.
	// (send_mail is locked, so the clean call asks for an unlock; the limit
	// would have said rate_limited otherwise.)
	res := e.call(ToolCallTool, map[string]any{"server": "slocked", "tool": "send_mail", "arguments": map[string]any{"to": "a@example.com"}})
	if p := payloadOf2(t, res); p.Code != CodeLocked {
		t.Errorf("clean call: code %q, want %q (not rate_limited)", p.Code, CodeLocked)
	}

	// A tool the filter hides does not exist: the answer is the one for an
	// unknown tool, not one that says there was a secret.
	if p := payloadOf(t, e, map[string]any{"server": "shidden", "tool": "get_secret", "arguments": map[string]any{"x": ghToken}}); p.Code != CodeUnknownTool {
		t.Errorf("hidden tool: code %q, want %q", p.Code, CodeUnknownTool)
	}

	// The schema check comes first: a call that cannot work is refused as such.
	if p := payloadOf(t, e, map[string]any{"server": "sblock", "tool": "echo", "arguments": map[string]any{"text": 12, "other": ghToken}}); p.Code != CodeInvalidArguments {
		t.Errorf("invalid arguments: code %q, want %q", p.Code, CodeInvalidArguments)
	}
}

func payloadOf2(t *testing.T, res *mcp.CallToolResult) errorPayload {
	t.Helper()
	if !res.IsError {
		t.Fatalf("call succeeded, want an error: %s", text(res))
	}
	var p errorPayload
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A server that warns reports the finding when the call is sent, not when a
// gate stops it.
func TestSecretScanWarnReportsOnlyCallsThatAreSent(t *testing.T) {
	e := newEnv(t, map[string]any{"wmail": func() map[string]any {
		cmd, args := fakemcp.StdioCommand()
		return map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "secretScan": true,
			"unlock": map[string]any{"tools": []string{"send_*"}}}
	}()})
	rec := &secretRecorder{}
	e.hub.opts.OnSecret = rec.on
	e.fails(ToolCallTool, map[string]any{"server": "wmail", "tool": "send_mail", "arguments": map[string]any{"to": ghToken}}, CodeLocked)
	if got := rec.events(); len(got) != 0 {
		t.Errorf("events = %+v for a call the unlock gate stopped, want none", got)
	}
}

// The blocked call is counted under its code in the call metrics.
func TestSecretScanBlockedCallHasItsOwnOutcome(t *testing.T) {
	e, _, _ := secretEnv(t)
	e.wake("sblock")
	var mu sync.Mutex
	var outcomes []string
	e.hub.opts.OnCall = func(ev CallEvent) {
		mu.Lock()
		defer mu.Unlock()
		outcomes = append(outcomes, ev.Server+"/"+ev.Tool+"/"+ev.Outcome)
	}
	e.fails(ToolCallTool, echoCall("sblock", ghToken), CodeSecretDetected)
	mu.Lock()
	defer mu.Unlock()
	if len(outcomes) != 1 || outcomes[0] != "sblock/echo/secret_detected" {
		t.Errorf("outcomes = %v, want sblock/echo/secret_detected", outcomes)
	}
}

// What an upstream protocol error says is passed on to the bot: it is scanned
// as well.
type failingBackend struct {
	Backend
	err error
}

func (b failingBackend) Call(context.Context, string, string, any) (*mcp.CallToolResult, error) {
	return nil, b.err
}

func TestSecretScanSeesTheTextOfAnUpstreamError(t *testing.T) {
	e := newEnv(t, secretServers())
	upstreamErr := fmt.Errorf("%w: %w", upstream.ErrProtocol, &jsonrpc.Error{Code: -32000, Message: "bad key " + ghToken})
	for name, tc := range map[string]struct {
		server    string
		wantError Code
	}{"block": {"sres", CodeSecretDetected}, "warn": {"swarn", CodeUpstreamError}} {
		h := New(failingBackend{Backend: e.sv, err: upstreamErr}, Options{Version: "test", MaxBodyBytes: 1 << 20})
		rec := &secretRecorder{}
		h.opts.OnSecret = rec.on
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
			Arguments: json.RawMessage(`{"server":"` + tc.server + `","tool":"echo","arguments":{"text":"x"}}`)}}
		res, err := h.forwardCall(auth.WithBot(t.Context(), "alpha"), req)
		if err != nil {
			t.Fatal(err)
		}
		if p := payloadOf2(t, res); p.Code != tc.wantError {
			t.Errorf("%s: code %q (%s), want %q", name, p.Code, p.Message, tc.wantError)
		} else if tc.wantError == CodeSecretDetected {
			noValue(t, name+": the message", p.Message)
		}
		if got := rec.events(); len(got) != 1 || got[0].Direction != DirectionResult {
			t.Errorf("%s: events = %+v, want one for the result", name, got)
		}
	}
}

// resultBackend answers every call with a fixed result.
type resultBackend struct {
	Backend
	res *mcp.CallToolResult
}

func (b resultBackend) Call(context.Context, string, string, any) (*mcp.CallToolResult, error) {
	return b.res, nil
}

// Every part of a result is scanned, not only the first text: other content,
// the structured content and the metadata are what a model reads as well.
func TestSecretScanSeesEveryPartOfAResult(t *testing.T) {
	e := newEnv(t, secretServers())
	for name, res := range map[string]*mcp.CallToolResult{
		"second text":        {Content: []mcp.Content{&mcp.TextContent{Text: "ok"}, &mcp.TextContent{Text: "k " + ghToken}}},
		"structured content": {Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}, StructuredContent: map[string]any{"a": []any{map[string]any{"k": ghToken}}}},
		"metadata":           {Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}, Meta: mcp.Meta{"note": ghToken}},
		"resource text": {Content: []mcp.Content{&mcp.EmbeddedResource{
			Resource: &mcp.ResourceContents{URI: "file:///x", Text: "k " + ghToken}}}},
		"resource link": {Content: []mcp.Content{&mcp.ResourceLink{URI: "https://x.example/?t=" + ghToken, Name: "x"}}},
	} {
		h := New(resultBackend{Backend: e.sv, res: res}, Options{Version: "test", MaxBodyBytes: 1 << 20})
		rec := &secretRecorder{}
		h.opts.OnSecret = rec.on
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
			Arguments: json.RawMessage(`{"server":"sres","tool":"echo","arguments":{"text":"x"}}`)}}
		out, err := h.forwardCall(auth.WithBot(t.Context(), "alpha"), req)
		if err != nil {
			t.Fatal(err)
		}
		if p := payloadOf2(t, out); p.Code != CodeSecretDetected {
			t.Errorf("%s: code %q, want %q", name, p.Code, CodeSecretDetected)
		}
		if got := rec.events(); len(got) != 1 {
			t.Errorf("%s: events = %+v, want one", name, got)
		}
	}
}

// What the scan cannot read is not called clean: block mode withholds it.
type unmarshalable struct{}

func (unmarshalable) MarshalJSON() ([]byte, error) { return nil, errors.New("no") }

func TestSecretScanResultThatCannotBeReadIsAFinding(t *testing.T) {
	e := newEnv(t, secretServers())
	res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}, StructuredContent: unmarshalable{}}
	for server, wantErr := range map[string]bool{"sres": true, "swarn": false} {
		h := New(resultBackend{Backend: e.sv, res: res}, Options{Version: "test", MaxBodyBytes: 1 << 20})
		rec := &secretRecorder{}
		h.opts.OnSecret = rec.on
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool,
			Arguments: json.RawMessage(`{"server":"` + server + `","tool":"echo","arguments":{"text":"x"}}`)}}
		out, err := h.forwardCall(auth.WithBot(t.Context(), "alpha"), req)
		if err != nil {
			t.Fatal(err)
		}
		if out.IsError != wantErr {
			t.Errorf("%s: IsError = %v, want %v", server, out.IsError, wantErr)
		}
		if got := rec.events(); len(got) != 1 || got[0].Findings[0].Kind != "scan-error" {
			t.Errorf("%s: events = %+v, want one scan-error", server, got)
		}
	}
}

// The scan never changes the arguments that the server receives.
func TestSecretScanLeavesTheArgumentsAlone(t *testing.T) {
	e, _, _ := secretEnv(t)
	res := e.call(ToolCallTool, map[string]any{"server": "swarn", "tool": "raw_args", "arguments": map[string]any{"b": 1, "a": "k " + ghToken}})
	if res.IsError || !strings.Contains(text(res), `"a":"k `+ghToken+`"`) {
		t.Errorf("raw_args = %q (error %v), want the arguments as sent", text(res), res.IsError)
	}
}
