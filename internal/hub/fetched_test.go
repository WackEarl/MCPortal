package hub

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func TestFetchedFileIsReported(t *testing.T) {
	sum := strings.Repeat("0a", 32)
	const query = "hunter2secret"
	entry := func(more map[string]any) map[string]any {
		m := map[string]any{"type": "download", "hosts": []string{"downloads.example.com"}, "directories": []string{"/downloads"}}
		maps.Copy(m, more)
		return m
	}
	cmd, args := fakemcp.StdioCommand()
	e := newEnv(t, map[string]any{
		"dl":       entry(nil),
		"redacted": entry(map[string]any{"redactResults": redactRules("*", "sha256", "size")}),
		"withheld": entry(map[string]any{"secretScan": map[string]any{"results": "block"}}),
		"stdio":    map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv()},
	})
	good := func(path string) func() (*mcp.CallToolResult, error) {
		return func() (*mcp.CallToolResult, error) {
			var structured any
			raw := `{"path":"` + path + `","size":4000000000,"sha256":"` + sum + `"}`
			_ = json.Unmarshal([]byte(raw), &structured)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: raw}}, StructuredContent: structured}, nil
		}
	}
	secret := "/downloads/ghp_" + strings.Repeat("aB3dE5gH7j", 3) + "KLmn56"
	for _, c := range []struct {
		name, server, tool string
		answer             func() (*mcp.CallToolResult, error)
		reported           bool
	}{
		{"plain", "dl", "download_file", good("/downloads/a"), true},
		{"redacted", "redacted", "download_file", good("/downloads/a"), true},
		{"withheld", "withheld", "download_file", good(secret), true},
		{"another type", "stdio", "download_file", good("/downloads/a"), false},
		{"another tool", "dl", "other", good("/downloads/a"), false},
		{"tool error", "dl", "download_file", func() (*mcp.CallToolResult, error) {
			res, _ := good("/downloads/a")()
			res.IsError = true
			return res, nil
		}, false},
		{"failed call", "dl", "download_file", func() (*mcp.CallToolResult, error) { return nil, errors.New("gone") }, false},
		{"no result", "dl", "download_file", func() (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: "text"}, nil
		}, false},
	} {
		for _, fail := range []bool{false, true} {
			h := newRedactHub(t, e.sv, nil, c.answer)
			var got []FetchedFile
			h.hub.opts.OnFetched = func(ctx context.Context, f FetchedFile) error {
				if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
					t.Errorf("%s: deadline %v, %v", c.name, ok, ctx.Err())
				}
				got = append(got, f)
				if fail {
					return errors.New("disk full")
				}
				return nil
			}
			// The bot is gone already when the file is there.
			ctx, cancel := context.WithCancel(auth.WithBot(t.Context(), "beta"))
			cancel()
			arguments, _ := json.Marshal(callArgs(c.server, c.tool, map[string]any{
				"url": "https://downloads.example.com/private/a?p=" + query, "dest_path": "/downloads/a"}))
			res, err := h.hub.forwardCall(ctx, &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: ToolCallTool, Arguments: arguments}})
			if err != nil {
				t.Fatal(err)
			}
			want := FetchedFile{"beta", c.server, "download_file", "downloads.example.com", sum, 4_000_000_000}
			if c.reported != (len(got) == 1) || c.reported && got[0] != want {
				t.Errorf("%s: reported %+v", c.name, got)
			}
			answer := text(res)
			switch c.name {
			case "plain":
				if res.IsError || !strings.Contains(answer, sum) {
					t.Errorf("plain: %s", answer)
				}
			case "redacted":
				if res.IsError || strings.Contains(answer, sum) || strings.Contains(answer, "4000000000") {
					t.Errorf("redacted: %s", answer)
				}
			case "withheld":
				if !res.IsError {
					t.Errorf("withheld: %s", answer)
				}
			}
			logs := h.logs.String()
			if strings.Contains(logs, query) || strings.Contains(logs, "/private/") {
				t.Errorf("%s: the log has the address:\n%s", c.name, logs)
			}
			if c.reported && fail != strings.Contains(logs, "writing the audit log failed") {
				t.Errorf("%s: fail %v, log:\n%s", c.name, fail, logs)
			}
		}
	}
}
