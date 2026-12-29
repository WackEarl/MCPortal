package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/download"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/store"
)

// downloadDial replaces the connections of the download server in tests.
var downloadDial func(ctx context.Context, network, address string) (net.Conn, error)

// downloadServer runs the server of the type "download" on stdin and stdout. The
// supervisor starts it with its settings in the environment.
func downloadServer(ctx context.Context, stderr io.Writer, getenv func(string) string) int {
	opts, err := download.ParseOptions(getenv(download.EnvOptions))
	if err != nil {
		fmt.Fprintln(stderr, "download-server:", err)
		return 2
	}
	opts.Version, opts.Dial = version, downloadDial
	d, err := download.New(opts)
	if err != nil {
		fmt.Fprintln(stderr, "download-server:", err)
		return 2
	}
	// The error of a closed connection is how every session ends.
	_ = d.Serve(ctx, &mcp.StdioTransport{}, slog.New(slog.NewTextHandler(stderr, nil)))
	return 0
}

// auditFetched writes a file that a download server has loaded to the audit log.
func auditFetched(db *store.Store) func(context.Context, hub.FetchedFile) error {
	return func(ctx context.Context, f hub.FetchedFile) error {
		return db.Audit(ctx, store.AuditEntry{
			Actor: f.Bot, Event: "file_fetched", Bot: f.Bot, Server: f.Server, Tool: f.Tool,
			Detail: fmt.Sprintf("host=%s sha256=%s bytes=%d", f.Host, f.SHA256, f.Size),
		})
	}
}
