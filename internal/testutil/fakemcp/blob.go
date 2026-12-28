package fakemcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// EnvBlob adds the blob tool to a stdio fake server.
const EnvBlob = "FAKE_BLOB"

// EnvCallLog names a file that gets one line per call of the blob tool.
const EnvCallLog = "FAKE_CALL_LOG"

// lineMarker asks PadWriter for an answer line of the length that follows it.
const lineMarker = "pad-line-to:"

type blobArgs struct {
	Bytes int  `json:"bytes,omitempty"`
	Line  int  `json:"line,omitempty"`
	Exit  bool `json:"exit,omitempty"`
}

// AddBlob adds the tool blob {bytes, line, exit} with readOnlyHint to s. It
// answers with a text of bytes characters. With line, the whole answer is a
// line of exactly that many bytes without its newline; the transport of s has
// to write through PadWriter then. With exit, the process exits instead of
// answering. Every call is noted in callLog, unless that is empty.
func AddBlob(s *mcp.Server, callLog string) {
	mcp.AddTool(s, &mcp.Tool{Name: "blob", Description: "Large answer.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, a blobArgs) (*mcp.CallToolResult, any, error) {
			if callLog != "" {
				f, err := os.OpenFile(callLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					return nil, nil, err
				}
				_, err = io.WriteString(f, "call\n")
				if err = errors.Join(err, f.Close()); err != nil {
					return nil, nil, err
				}
			}
			if a.Exit {
				os.Exit(3)
			}
			if a.Line > 0 {
				return text(fmt.Sprintf("%s%d;", lineMarker, a.Line)), nil, nil
			}
			return text(strings.Repeat("A", a.Bytes)), nil, nil
		})
}

// PadWriter pads an answer that carries the marker of the blob tool with
// spaces inside its JSON object. It relies on one Write per message.
func PadWriter(w io.Writer) io.WriteCloser { return padWriter{w} }

type padWriter struct{ w io.Writer }

func (p padWriter) Write(b []byte) (int, error) {
	_, rest, ok := bytes.Cut(b, []byte(lineMarker))
	if !ok {
		return p.w.Write(b)
	}
	var want int
	if _, err := fmt.Sscanf(string(rest[:min(len(rest), 32)]), "%d;", &want); err != nil {
		return 0, fmt.Errorf("pad marker: %w", err)
	}
	pad := want - (len(b) - 1) // the newline does not count
	if pad < 0 {
		return 0, fmt.Errorf("answer is already longer than %d bytes", want)
	}
	if _, err := p.w.Write([]byte("{" + strings.Repeat(" ", pad) + string(b[1:]))); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (padWriter) Close() error { return nil }
