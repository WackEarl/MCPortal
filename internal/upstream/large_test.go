package upstream

import (
	"context"
	"errors"
	"io"
	"strings"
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
			// The line did not break the session.
			if _, err := blob(t, s, map[string]any{"bytes": 10}); err != nil {
				t.Fatalf("Call(blob) afterwards: %v", err)
			}
		})
	}
}

func TestLargeResultOverTheLimit(t *testing.T) {
	for name, docker := range map[string]bool{"stdio": false, "docker": true} {
		t.Run(name, func(t *testing.T) {
			s := blobSession(t, docker, 0)
			_, err := blob(t, s, map[string]any{"line": 16<<20 + 1})
			if !errors.Is(err, ErrTransport) || !errors.Is(err, ErrResultTooLarge) {
				t.Fatalf("Call(blob) error = %v, want ErrTransport and ErrResultTooLarge", err)
			}
			if tl, ok := errors.AsType[*ResultTooLargeError](err); !ok || tl.Limit != 16<<20 {
				t.Errorf("limit in %v = %+v, want 16 MiB", err, tl)
			}
			if strings.Contains(err.Error(), "pad-line") || len(err.Error()) > 300 {
				t.Errorf("the error quotes the answer: %.400s", err)
			}
		})
	}
}

// chunkReader returns one chunk per Read.
type chunkReader struct{ chunks []string }

func (c *chunkReader) Read(p []byte) (int, error) {
	if len(c.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[0])
	c.chunks = c.chunks[1:]
	return n, nil
}

func (*chunkReader) Close() error { return nil }

func TestLargeResultReader(t *testing.T) {
	for _, tt := range []struct {
		name   string
		chunks []string
		want   string
		large  bool
	}{
		{"at the limit", []string{"abcd\n"}, "abcd\n", false},
		{"over the limit", []string{"abcde\n"}, "abcd", true},
		{"every line has the whole limit", []string{"abcd\nabcd\n", "abcd\n"}, "abcd\nabcd\nabcd\n", false},
		{"over in a later read", []string{"x\nab", "cde"}, "x\nabcd", true},
		{"over in a later line", []string{"ab\nabcde"}, "ab\nabcd", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &lineLimitReader{r: &chunkReader{tt.chunks}, limit: 4}
			got, err := io.ReadAll(r)
			if string(got) != tt.want || errors.Is(err, ErrResultTooLarge) != tt.large || !tt.large && err != nil {
				t.Errorf("read %q, %v; want %q, too large %v", got, err, tt.want, tt.large)
			}
			if _, err := r.Read(make([]byte, 8)); tt.large && !errors.Is(err, ErrResultTooLarge) {
				t.Errorf("next Read() error = %v, want the same again", err)
			}
		})
	}
}
