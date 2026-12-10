package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func fakeConfig(t *testing.T, names ...string) string {
	t.Helper()
	cmd, args := fakemcp.StdioCommand()
	servers := map[string]any{}
	for _, n := range names {
		s := map[string]any{"command": cmd, "args": args, "env": fakemcp.StdioEnv(), "description": "fake " + n}
		if n == "mail" {
			s["unlock"] = map[string]any{"tools": []string{"send_*"}}
		}
		servers[n] = s
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": servers})
	return writeConfig(t, string(b))
}

func TestParityCLI(t *testing.T) {
	_, prev, _ := startServe(t, fakeConfig(t, "notes", "mail"))
	_, same, _ := startServe(t, fakeConfig(t, "notes", "mail"))
	calls := filepath.Join(t.TempDir(), "calls.json")
	if err := os.WriteFile(calls, []byte(`[{"server": "notes", "tool": "echo", "arguments": {"text": "hi"}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		return map[string]string{"MCPORTAL_PARITY_PREVIOUS_TOKEN": botToken(t), "MCPORTAL_PARITY_NEXT_TOKEN": botToken(t)}[k]
	}
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"parity", "--previous", prev + "/hub", "--next", same + "/hub", "--calls", calls, "--all-tools"}, strings.NewReader(""), &out, &errOut, env)
	if code != 0 || !strings.Contains(out.String(), ", 0 differences") {
		t.Fatalf("parity of two equal hubs = %d\n%s%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{"same meta-tools: call_tool", "same servers: mail", "same tools notes:", "call notes.echo: same result"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	_, other, _ := startServe(t, fakeConfig(t, "notes"))
	out.Reset()
	code = run(t.Context(), []string{"parity", "--previous", prev + "/hub", "--next", other + "/hub"}, strings.NewReader(""), &out, &errOut, env)
	if code != 1 || !strings.Contains(out.String(), "DIFF servers: mail is missing") {
		t.Errorf("parity with a missing server = %d\n%s", code, out.String())
	}

	for _, args := range [][]string{{"parity"}, {"parity", "--previous", prev}, {"parity", "--previous", prev, "--next", same, "--calls", "/nonexistent"}} {
		if code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, env); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}
	if code := run(t.Context(), []string{"parity", "--previous", prev, "--next", same}, strings.NewReader(""), &out, &errOut, func(string) string { return "" }); code != 2 {
		t.Errorf("parity without tokens = %d, want 2", code)
	}
}
