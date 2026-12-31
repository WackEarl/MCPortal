package hub

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// omitServer is a server that leaves fields out of the results of tool.
func omitServer(tool string, fields ...string) map[string]any {
	cmd, args := fakemcp.StdioCommand()
	s := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()}
	if len(fields) > 0 {
		s["omitResultFields"] = redactRules(tool, fields...)
	}
	return s
}

func TestOmitResultFields(t *testing.T) {
	const (
		doc  = `{"id":9007199254740993,"description":"long","by":{"Created_By":{"id":1},"n":2}}`
		left = `{"id":9007199254740993,"by":{"n":2}}`
		note = "[MCPortal left out these fields of the result: created_by, description]"
	)
	answer := func() *mcp.CallToolResult {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: doc}, &mcp.TextContent{Text: "description: kept, this is no JSON"}, &mcp.TextContent{Text: doc}},
			StructuredContent: json.RawMessage(doc),
		}
	}
	call := func(t *testing.T, server map[string]any, tool string, res *mcp.CallToolResult) *mcp.CallToolResult {
		t.Helper()
		e := newEnv(t, map[string]any{"om": server})
		return newRedactHub(t, e.sv, nil, fixed(res)).call("alpha", "om", tool, false)
	}
	texts := func(res *mcp.CallToolResult) []string {
		var out []string
		for _, c := range res.Content {
			out = append(out, c.(*mcp.TextContent).Text)
		}
		return out
	}
	rules := omitServer("get_*", "description", "created_by", "unused")

	t.Run("text and structured content", func(t *testing.T) {
		res := answer()
		before := asJSON(t, res)
		out := call(t, rules, "get_task", res)
		want := []string{left, "description: kept, this is no JSON", left, note}
		if got := texts(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("texts = %q, want %q", got, want)
		}
		if got := asJSON(t, out.StructuredContent); got != left {
			t.Errorf("structuredContent = %s", got)
		}
		if asJSON(t, res) != before {
			t.Error("the result of the server was changed")
		}
	})
	for name, c := range map[string]struct {
		server map[string]any
		tool   string
		res    *mcp.CallToolResult
	}{
		"error of the tool": {rules, "get_task", &mcp.CallToolResult{IsError: true, Content: answer().Content, StructuredContent: answer().StructuredContent}},
		"another tool":      {rules, "list_tasks", answer()},
		"without setting":   {omitServer(""), "get_task", answer()},
		"nothing to remove": {rules, "get_task", one(&mcp.TextContent{Text: `{"id":1}`})},
	} {
		t.Run(name, func(t *testing.T) {
			if out := call(t, c.server, c.tool, c.res); out != c.res {
				t.Errorf("the result is not the one of the server: %s", asJSON(t, out))
			}
		})
	}
	t.Run("reload", func(t *testing.T) {
		e := newEnv(t, map[string]any{"om": omitServer("")})
		r := newRedactHub(t, e.sv, nil, fixed(one(&mcp.TextContent{Text: doc})))
		if got := text(r.call("alpha", "om", "get_task", false)); got != doc {
			t.Fatalf("before the reload: %s", got)
		}
		cfg, err := config.Parse([]byte(asJSON(t, map[string]any{"mcpServers": map[string]any{"om": rules}})), os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.sv.Reload(t.Context(), cfg); err != nil {
			t.Fatal(err)
		}
		if got := text(r.call("alpha", "om", "get_task", false)); got != left {
			t.Errorf("after the reload: %s", got)
		}
	})
	t.Run("redaction still applies", func(t *testing.T) {
		server := omitServer("*", "description")
		server["redactResults"] = redactRules("*", "key")
		out := call(t, server, "get_task", one(&mcp.TextContent{Text: `{"description":"d","key":"` + redactValue + `"}`}))
		want := []string{`{"key":"[redacted]"}`, "[MCPortal left out these fields of the result: description]"}
		if got := texts(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("texts = %q, want %q", got, want)
		}
	})
	t.Run("the scan sees a left out field", func(t *testing.T) {
		server := omitServer("*", "description")
		server["secretScan"] = map[string]any{"results": "block"}
		out := call(t, server, "get_task", one(&mcp.TextContent{Text: `{"description":"` + ghToken + `"}`}))
		if !out.IsError || strings.Contains(asJSON(t, out), "left out") {
			t.Errorf("result = %s, want it blocked", asJSON(t, out))
		}
	})
}
