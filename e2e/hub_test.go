package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// bearerTransport adds the bot's token to every request.
type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	r.Header.Set("X-Forwarded-For", "10.88.0.1")
	return b.next.RoundTrip(r)
}

// bot is a client of MCPortal's /hub with the token of one provisioned bot.
type bot struct {
	t    *testing.T
	name string
	cs   *mcp.ClientSession
}

// newBot connects as the bot e2e-NN (1 to 24). Scenarios use their own bot, so
// that a request, a grant or a denial of one never touches another.
func newBot(t *testing.T, n int) *bot {
	t.Helper()
	name := fmt.Sprintf("e2e-%02d", n)
	token := secret(t, "bot_"+name)
	client := mcp.NewClient(&mcp.Implementation{Name: "mcportal-e2e", Version: "1"}, nil)
	hc := &http.Client{Timeout: 3 * time.Minute, Transport: bearerTransport{token: token, next: http.DefaultTransport}}
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: stack.mcportal + "/hub", HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect %s to /hub: %v", name, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &bot{t: t, name: name, cs: cs}
}

// toolResult is what a meta-tool of the hub answered.
type toolResult struct {
	IsError bool
	Text    string
	// Data is the structured content: the answer, or for an error the code,
	// the message and, for a locked call, the unlock request.
	Data map[string]any
}

// Code is the error code of a failed call (” for success).
func (r toolResult) Code() string {
	if !r.IsError {
		return ""
	}
	s, _ := r.Data["code"].(string)
	if s == "" {
		s, _, _ = strings.Cut(r.Text, ":")
	}
	return s
}

// unlockRequest is the pending request of a locked call or of request_unlock.
type unlockRequest struct {
	RequestID, Code, ApprovalURL, UnlockURL, ApprovalError string
	Minutes                                                int
}

// Unlock returns the unlock request in the answer, if there is one.
func (r toolResult) Unlock() (unlockRequest, bool) {
	m, ok := r.Data["unlock"].(map[string]any)
	if !ok {
		return unlockRequest{}, false
	}
	s := func(k string) string { v, _ := m[k].(string); return v }
	minutes, _ := m["minutes"].(float64)
	return unlockRequest{RequestID: s("requestId"), Code: s("code"), ApprovalURL: s("approvalUrl"), UnlockURL: s("unlockUrl"), ApprovalError: s("approvalError"), Minutes: int(minutes)}, true
}

// meta calls a meta-tool of the hub (list_servers, call_tool, request_unlock, ...).
func (b *bot) meta(tool string, args map[string]any) toolResult {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(b.t.Context(), 3*time.Minute)
	defer cancel()
	res, err := b.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		b.t.Fatalf("%s %s: %v", b.name, tool, err)
	}
	out := toolResult{IsError: res.IsError, Data: map[string]any{}}
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			out.Text += tc.Text
		}
	}
	if res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			_ = json.Unmarshal(raw, &out.Data)
		}
	}
	if len(out.Data) == 0 && out.Text != "" {
		_ = json.Unmarshal([]byte(out.Text), &out.Data)
	}
	return out
}

// call is call_tool on the dummy server.
func (b *bot) call(tool string, args map[string]any) toolResult {
	b.t.Helper()
	return b.meta("call_tool", map[string]any{"server": "dummy", "tool": tool, "arguments": args})
}

// echo is the locked tool of the dummy server.
func (b *bot) echo(text string) toolResult {
	b.t.Helper()
	return b.call("echo", map[string]any{"text": text})
}

// requestWindow asks for a time window for echo.
func (b *bot) requestWindow(minutes int, reason string) toolResult {
	b.t.Helper()
	args := map[string]any{"server": "dummy", "tool": "echo", "minutes": minutes}
	if reason != "" {
		args["reason"] = reason
	}
	return b.meta("request_unlock", args)
}

// mustLocked fails unless the result is the answer of a locked call with a
// pending request, and returns that request.
func mustLocked(tb testing.TB, r toolResult) unlockRequest {
	tb.Helper()
	if r.Code() != "locked" {
		tb.Fatalf("want a locked call, got error=%v code=%q: %s", r.IsError, r.Code(), clip(r.Text, 300))
	}
	u, ok := r.Unlock()
	if !ok || u.Code == "" {
		tb.Fatalf("a locked call without an unlock request: %s", clip(r.Text, 300))
	}
	return u
}

// text is the text of a successful dummy call.
func (r toolResult) isOK(want string) bool { return !r.IsError && strings.Contains(r.Text, want) }

// waitCallOK repeats the call until it works (the approval reaches MCPortal by
// callback or by polling within a few seconds) and returns the answer. A call
// that works with a single-call grant uses the grant up, so use it for the
// call that is meant to run.
func (b *bot) waitEcho(text string) toolResult {
	b.t.Helper()
	var last toolResult
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		last = b.echo(text)
		if !last.IsError {
			return last
		}
		if last.Code() != "locked" {
			b.t.Fatalf("waiting for the unlock: unexpected error %q: %s", last.Code(), clip(last.Text, 300))
		}
		time.Sleep(500 * time.Millisecond)
	}
	b.t.Fatalf("the call stayed locked for 45 s after the approval: %s", clip(last.Text, 300))
	return last
}

// dummyStats are the counters of the dummy server.
type dummyStats struct {
	Echo, Ping int64
	Down       bool
}

func getDummyStats(tb testing.TB) dummyStats {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, stack.dummy+"/ctl/stats", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tb.Fatalf("dummy stats: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var s dummyStats
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		tb.Fatalf("dummy stats: %v", err)
	}
	return s
}

// setDummyDown makes the dummy server refuse (503) or accept MCP requests again.
func setDummyDown(tb testing.TB, down bool) {
	tb.Helper()
	p := "/ctl/up"
	if down {
		p = "/ctl/down"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, stack.dummy+p, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		tb.Fatalf("dummy %s: %v", p, err)
	}
	_ = resp.Body.Close()
}
