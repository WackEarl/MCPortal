// Package fakemcp is an MCP server for tests. It runs in-process over HTTP
// (httptest) or as a stdio child process by re-executing the test binary.
package fakemcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// EnvMode selects the fake server mode in a re-executed test binary.
const EnvMode = "MCPORTAL_FAKE_MCP"

// MaybeRunStdio serves the fake server on stdin/stdout and exits the process
// if the test binary was started as a fake server. Call it from TestMain.
func MaybeRunStdio(ctx context.Context) {
	if os.Getenv(EnvMode) != "stdio" {
		return
	}
	if os.Getenv("FAKE_FAIL_START") == "1" {
		if os.Getenv("FAKE_FAIL_STDERR") == "1" {
			// Like a server that reports its configuration problem, and
			// echoes a secret while doing so.
			fmt.Fprintln(os.Stderr, "fatal: cannot start")
			fmt.Fprintln(os.Stderr, "auth failed for token "+os.Getenv("API_TOKEN"))
		}
		os.Exit(7)
	}
	fmt.Fprintln(os.Stderr, "fake server starting")
	if n, err := strconv.Atoi(os.Getenv("FAKE_STDERR_BYTES")); err == nil && n > 0 {
		// One huge line without a newline, written before the handshake.
		_, _ = os.Stderr.Write([]byte(strings.Repeat("x", n)))
		fmt.Fprintln(os.Stderr)
	}
	server := NewServer()
	if method := os.Getenv("FAKE_REJECT"); method != "" {
		Reject(server, method, "rejected credential "+os.Getenv("API_TOKEN"))
	}
	var transport mcp.Transport = &mcp.StdioTransport{}
	if os.Getenv(EnvBlob) == "1" {
		AddBlob(server, os.Getenv(EnvCallLog))
		transport = &mcp.IOTransport{Reader: os.Stdin, Writer: PadWriter(os.Stdout)}
	}
	err := server.Run(ctx, transport)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// Reject makes s answer every request of method with a JSON-RPC error that
// has message, also in its data.
func Reject(s *mcp.Server, method, message string) {
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, m string, req mcp.Request) (mcp.Result, error) {
			if m != method {
				return next(ctx, m, req)
			}
			data, err := json.Marshal(map[string]string{"detail": message})
			if err != nil {
				return nil, err
			}
			return nil, &jsonrpc.Error{Code: -32602, Message: message, Data: data}
		}
	})
}

// StdioCommand returns command and args that start the fake server as a
// child of the current test binary.
func StdioCommand() (string, []string) {
	return os.Args[0], []string{"-test.run=^$"}
}

// StdioEnv is the environment entry a server config needs so that the
// re-executed test binary acts as the fake server.
func StdioEnv() map[string]string { return map[string]string{EnvMode: "stdio"} }

type textArgs struct {
	Text string `json:"text"`
}

type mailArgs struct {
	To string `json:"to,omitempty"`
}

type slowArgs struct {
	Millis   int  `json:"ms"`
	Progress bool `json:"progress,omitempty"`
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// NewServer returns the fake server with these tools:
//   - echo {text}: returns text
//   - slow {ms, progress}: sleeps, optionally sending progress every 20 ms
//   - crash: exits the process (stdio only)
//   - env: returns the environment as sorted KEY=VALUE lines
//   - odd_schema: a tool whose input schema cannot be used
//   - ids: returns "uid gid pgid pid"
//   - spawn: starts a grandchild "sleep 300" and returns its pid
//   - read_status (readOnlyHint), fail (isError result), get_secret, send_mail
func NewServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1.0.0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Echo text.\nSecond line."},
		func(_ context.Context, _ *mcp.CallToolRequest, a textArgs) (*mcp.CallToolResult, any, error) {
			return text(a.Text), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "slow", Description: "Sleep."},
		func(ctx context.Context, req *mcp.CallToolRequest, a slowArgs) (*mcp.CallToolResult, any, error) {
			deadline := time.After(time.Duration(a.Millis) * time.Millisecond)
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			n := 0.0
			for {
				select {
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-deadline:
					return text("done"), nil, nil
				case <-tick.C:
					if a.Progress {
						n++
						_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
							ProgressToken: req.Params.GetProgressToken(), Progress: n,
						})
					}
				}
			}
		})
	mcp.AddTool(s, &mcp.Tool{Name: "crash", Description: "Exit the process."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			os.Exit(3)
			return nil, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "env", Description: "Environment."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			e := os.Environ()
			slices.Sort(e)
			return text(strings.Join(e, "\n")), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "ids", Description: "Process ids."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			pgid, _ := syscall.Getpgid(0)
			return text(fmt.Sprintf("%d %d %d %d", os.Getuid(), os.Getgid(), pgid, os.Getpid())), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "read_parent_environ", Description: "Try to read the parent's environment."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			b, err := os.ReadFile("/proc/" + strconv.Itoa(os.Getppid()) + "/environ")
			if err != nil {
				return text("BLOCKED: " + err.Error()), nil, nil //nolint:nilerr // the denial is the answer
			}
			return text(fmt.Sprintf("ALLOWED %d bytes", len(b))), nil, nil
		})
	// raw_args answers with the argument bytes exactly as they arrived.
	s.AddTool(&mcp.Tool{Name: "raw_args", Description: "Raw arguments.", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return text(string(req.Params.Arguments)), nil
		})
	// odd_schema has an input schema no validator can use (a $ref to nowhere):
	// calls must pass through unchecked.
	s.AddTool(&mcp.Tool{Name: "odd_schema", Description: "Unusable schema.", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"x": map[string]any{"$ref": "#/$defs/missing"}}, "required": []string{"y"}}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return text("odd " + string(req.Params.Arguments)), nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "spawn", Description: "Start a grandchild."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			// The grandchild must outlive this call; it ends with its
			// process group.
			cmd := exec.Command("sleep", "300")
			if err := cmd.Start(); err != nil {
				return nil, nil, err
			}
			go func() { _ = cmd.Wait() }() // reaped when the group is killed
			return text(strconv.Itoa(cmd.Process.Pid)), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "read_status", Description: "Read-only status.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return text("status ok"), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "fail", Description: "Return a tool error."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			r := text("it failed")
			r.IsError = true
			return r, nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "get_secret", Description: "Filtered in tests."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return text("secret"), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "send_mail", Description: "Locked in tests."},
		func(_ context.Context, _ *mcp.CallToolRequest, a mailArgs) (*mcp.CallToolResult, any, error) {
			return text("sent to " + a.To), nil, nil
		})
	return s
}
