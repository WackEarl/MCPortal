// Command sandbox-probe is a tiny stdio MCP server for testing the Docker
// sandbox. Its single tool, "probe", tries things a sandboxed server must not
// be able to do (read MCPortal's data, config and environment, reach the
// network, write outside /tmp) and reports for each one whether it was
// BLOCKED or ALLOWED. It is a test artifact: it is built into
// ghcr.io/wackearl/mcportal-probe by the probe-image workflow and is not part
// of a release.
//
// Environment (all optional): PROBE_DATA is MCPortal's data directory,
// PROBE_CONFIG MCPortal's config file, PROBE_TARGET a host:port for the TCP
// check (default 1.1.1.1:80).
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type in struct{}

// try runs one probe and formats the verdict. Only the first part of the
// error (up to the first colon) is shown.
func try(name string, f func() error) string {
	if err := f(); err != nil {
		return "PROBE " + name + ": BLOCKED (" + strings.SplitN(err.Error(), ":", 2)[0] + ")"
	}
	return "PROBE " + name + ": ALLOWED"
}

func target() string {
	if t := os.Getenv("PROBE_TARGET"); t != "" {
		return t
	}
	return "1.1.1.1:80"
}

func dial(addr string) error {
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(context.Background(), "tcp", addr)
	if err == nil {
		_ = c.Close()
	}
	return err
}

// report runs all probes and returns one line per result. Reading and writing
// the paths below is the whole point, so gosec is silenced for the function.
//
//nolint:gosec // deliberate file access to test the sandbox
func report() []string {
	data := os.Getenv("PROBE_DATA")
	out := []string{fmt.Sprintf("uid=%d", os.Getuid())}
	out = append(out,
		try("read_mcportal_db", func() error {
			f, err := os.Open(data + "/mcportal.db")
			if err == nil {
				_ = f.Close()
			}
			return err
		}),
		try("list_mcportal_data", func() error { _, err := os.ReadDir(data); return err }),
		try("read_mcportal_config", func() error { _, err := os.ReadFile(os.Getenv("PROBE_CONFIG")); return err }),
		try("read_parent_environ", func() error {
			b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", os.Getppid()))
			if err == nil && !strings.Contains(string(b), "MCPSBX_CANARY") {
				return errors.New("no canary")
			}
			return err
		}),
		try("tcp_connect", func() error { return dial(target()) }),
		try("write_home", func() error { return os.WriteFile(os.Getenv("HOME")+"/.mcpsbx-probe", []byte("x"), 0o600) }),
		try("write_rootfs", func() error { return os.WriteFile("/probe-write", []byte("x"), 0o600) }),
		try("write_tmp", func() error { return os.WriteFile("/tmp/probe-write", []byte("x"), 0o600) }),
		try("docker_proxy_tcp", func() error { return dial("sandbox-proxy:2375") }),
	)
	var names []string
	for _, e := range os.Environ() {
		names = append(names, strings.SplitN(e, "=", 2)[0])
	}
	return append(out, "own env: "+strings.Join(names, " "))
}

func main() {
	s := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "probe", Description: "sandbox probe"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(report(), "\n")}}}, nil, nil
	})
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-probe:", err)
		os.Exit(1)
	}
}
