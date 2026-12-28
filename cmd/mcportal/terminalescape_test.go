package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// hostile is text an upstream could send: an escape sequence, a direction
// override and a line break that starts what looks like a finding.
const hostile = "x\x1b[2J\u202e\nsame forged"

const hostileShown = `x\u001b[2J\u202e\nsame forged`

// fakeHub answers the meta-tools that parity asks.
func fakeHub(t *testing.T, listError bool) string {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "hub", Version: "1"}, nil)
	answer := func(name string, out any, isError bool) {
		s.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if isError {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: hostile}}}, nil
			}
			return &mcp.CallToolResult{StructuredContent: out}, nil
		})
	}
	answer("list_servers", map[string]any{"servers": []any{map[string]any{"name": hostile, "status": "up"}}}, listError)
	answer("list_tools", map[string]any{"tools": []any{map[string]any{"name": hostile}}}, false)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

func checkOneLine(t *testing.T, out string) {
	t.Helper()
	if strings.ContainsAny(out, "\x1b\u202e") || strings.Contains(out, "\nsame forged") {
		t.Errorf("upstream text reaches the terminal: %q", out)
	}
}

func TestParityTerminalEscapes(t *testing.T) {
	env := func(k string) string {
		if strings.HasSuffix(k, "_FILE") {
			return ""
		}
		return "token"
	}
	for _, listError := range []bool{false, true} {
		url := fakeHub(t, listError)
		var out, errOut bytes.Buffer
		run(t.Context(), []string{"parity", "--previous", url, "--next", url}, strings.NewReader(""), &out, &errOut, env)
		checkOneLine(t, out.String())
		checkOneLine(t, errOut.String())
		if listError {
			if !strings.Contains(errOut.String(), "parity: ") || !strings.Contains(errOut.String(), hostileShown) {
				t.Errorf("error = %q", errOut.String())
			}
			continue
		}
		for _, want := range []string{"tools " + hostileShown + ": ", ": " + hostileShown + "\n"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("output lacks %q: %q", want, out.String())
			}
		}
	}
}

func TestPackagesTerminalEscapes(t *testing.T) {
	for _, tt := range []struct {
		name, failing, want string
		args                []string
	}{
		{"install", "install", "error      ", []string{"packages", "install"}},
		{"outdated", "view", "error    ", []string{"update"}},
		{"update install", "install", "install failed", []string{"update", "--install"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := useFakeNPM(t)
			failingNPM(t, e, tt.failing)
			code, out := runMain(t, append(tt.args, "--config", packageConfig(t, "1.0.0"))...)
			if code == 0 || !strings.Contains(out, tt.want) || !strings.Contains(out, `boom \u001b[2J\u202e`+"\nsecond line") {
				t.Errorf("code %d, output %q", code, out)
			}
			if strings.ContainsAny(out, "\x1b\u202e") {
				t.Errorf("installer output reaches the terminal: %q", out)
			}
		})
	}
	t.Run("installed path", func(t *testing.T) {
		useFakeNPM(t)
		t.Setenv("MCPORTAL_PACKAGES", filepath.Join(t.TempDir(), "p\x1b\u202e\nx"))
		code, out := runMain(t, "packages", "install", "--config", packageConfig(t, "1.0.0"))
		if code != 0 || !strings.Contains(out, `p\u001b\u202e\nx`) || strings.ContainsAny(out, "\x1b\u202e") {
			t.Errorf("code %d, output %q", code, out)
		}
	})
}

// failingNPM makes the fake npm fail at the command with hostile output.
func failingNPM(t *testing.T, e npmEnv, command string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(e.log), "npm")
	script := strings.Replace(fakeNPM, `case "$1" in`, `if [ "$1" = `+command+` ]; then printf 'boom \033[2J\342\200\256\nsecond line\n' >&2; exit 1; fi
case "$1" in`, 1)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}
