package upstream

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/testutil/fakedocker"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

// blobSession connects to a fake server that has the blob tool, as a stdio
// child or in a sandbox.
func blobSession(t *testing.T, docker bool, limit int64) *Session {
	t.Helper()
	opts := Options{MaxResultBytes: limit}
	if !docker {
		return connect(t.Context(), t, stdioServer(map[string]string{fakemcp.EnvBlob: "1"}), opts)
	}
	d := fakedocker.New(t)
	d.AddImage(sandboxImage)
	d.Program = func(ctx context.Context, stdin io.Reader, stdout, _ io.Writer) {
		s := fakemcp.NewServer()
		fakemcp.AddBlob(s, "")
		_ = s.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: fakemcp.PadWriter(stdout)})
	}
	opts.Sandbox = sandboxOpts(d).Sandbox
	return connect(t.Context(), t, sandboxServer(), opts)
}

func blob(t *testing.T, s *Session, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()
	// The race detector makes the SDK need up to two minutes for an answer
	// of this size.
	return s.Call(t.Context(), "blob", args, 8*time.Minute)
}

func TestLargeResultArrives(t *testing.T) {
	for name, docker := range map[string]bool{"stdio": false, "docker": true} {
		t.Run(name, func(t *testing.T) {
			s := blobSession(t, docker, 64<<20)
			res, err := blob(t, s, map[string]any{"bytes": 20 << 20})
			if err != nil {
				t.Fatalf("Call(blob) error = %v", err)
			}
			if got := len(resultText(t, res)); got != 20<<20 {
				t.Errorf("result has %d bytes, want %d", got, 20<<20)
			}
		})
	}
}

// An answer has the whole limit: what came before (the handshake) does not
// count.
func TestLargeResultAtTheLimit(t *testing.T) {
	for name, docker := range map[string]bool{"stdio": false, "docker": true} {
		t.Run(name, func(t *testing.T) {
			s := blobSession(t, docker, 0) // the default, 16 MiB
			if _, err := blob(t, s, map[string]any{"line": 16 << 20}); err != nil {
				t.Fatalf("Call(blob) at the limit: %v", err)
			}
		})
	}
}
