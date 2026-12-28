package hub

import (
	"maps"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

func TestLargeResultIsExplained(t *testing.T) {
	cmd, args := fakemcp.StdioCommand()
	env := fakemcp.StdioEnv()
	maps.Copy(env, map[string]string{fakemcp.EnvBlob: "1"})
	e := newEnv(t, map[string]any{"big": map[string]any{"command": cmd, "args": args, "env": env}})

	msg := e.fails("call_tool", map[string]any{"server": "big", "tool": "blob", "arguments": map[string]any{"bytes": 17 << 20}}, CodeUpstreamError)
	want := `server "big" sent an answer that is larger than MCPortal accepts (16 MiB), so the connection was closed; the call may have run; ask for less data`
	if !strings.HasSuffix(msg, want) || strings.Contains(msg, "AAAA") {
		t.Errorf("message = %.400q, want %q", msg, want)
	}
}
