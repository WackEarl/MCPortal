package download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// Command is the subcommand of mcportal that runs the server.
	Command = "download-server"
	// EnvOptions is the variable that has the Options of the server.
	EnvOptions = "MCPORTAL_DOWNLOAD_SERVER"
	// ToolName is the only tool of the server.
	ToolName = "download_file"

	// progressInterval must stay far below the time after which the hub gives up
	// a call that says nothing.
	progressInterval = 10 * time.Second
)

// ParseOptions reads the value of EnvOptions.
func ParseOptions(value string) (Options, error) {
	var o Options
	if value == "" {
		return o, errors.New(EnvOptions + " is not set: MCPortal starts this command itself, for a server of type \"download\"")
	}
	if err := json.Unmarshal([]byte(value), &o); err != nil {
		return o, errors.New(EnvOptions + " cannot be read")
	}
	return o, nil
}

type input struct {
	URL       string `json:"url" jsonschema:"https address of the file, without a port, user name or fragment"`
	DestPath  string `json:"dest_path" jsonschema:"absolute path of the file to write; missing directories are created"`
	SHA256    string `json:"sha256,omitempty" jsonschema:"expected SHA-256 of the file (64 hex digits); if it differs, nothing is written"`
	MaxBytes  *int64 `json:"max_bytes,omitempty" jsonschema:"largest accepted size in bytes, below the limit of the server"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"replace the file at dest_path if there is one (default false)"`
}

// Serve answers on transport until it closes or ctx ends. It returns once the
// running downloads have stopped and deleted their unfinished files.
func (d *Downloader) Serve(ctx context.Context, transport mcp.Transport, log *slog.Logger) error {
	return d.serve(ctx, transport, log, progressInterval)
}

func (d *Downloader) serve(ctx context.Context, transport mcp.Transport, log *slog.Logger, interval time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		for range cap(d.slots) { // held by the downloads that run
			d.slots <- struct{}{}
		}
	}()
	yes, no := true, false
	s := mcp.NewServer(&mcp.Implementation{Name: "mcportal-download", Version: d.opts.Version}, nil)
	mcp.AddTool(s, &mcp.Tool{
		Name: ToolName,
		Description: fmt.Sprintf("Load a file over HTTPS directly into a directory of the server; the content does not go through the conversation. "+
			"Allowed hosts (* stands for characters inside one label): %s. Allowed directories: %s. At most %d MiB and %s per file.",
			strings.Join(d.opts.Hosts, ", "), strings.Join(d.opts.Directories, ", "), d.opts.MaxBytes>>20, d.opts.Timeout),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &yes, IdempotentHint: no, OpenWorldHint: &yes},
	}, func(call context.Context, req *mcp.CallToolRequest, in input) (*mcp.CallToolResult, Result, error) {
		call, stop := context.WithCancel(call)
		defer stop()
		defer context.AfterFunc(ctx, stop)()
		defer reportProgress(call, req, interval)()
		r := Request{URL: in.URL, Path: in.DestPath, SHA256: in.SHA256, Overwrite: in.Overwrite}
		if in.MaxBytes != nil {
			if *in.MaxBytes < 1 {
				return nil, Result{}, refuse("max_bytes must be from 1 to %d", d.opts.MaxBytes)
			}
			r.MaxBytes = *in.MaxBytes
		}
		start := time.Now()
		res, err := d.Get(call, r)
		attrs := []any{"host", d.hostOf(in.URL), "seconds", int(time.Since(start).Seconds())}
		if err != nil {
			log.Info("download failed", append(attrs, "error", err.Error())...)
			return nil, Result{}, err
		}
		log.Info("download finished", append(attrs, "bytes", res.Size, "sha256", res.SHA256)...)
		return nil, res, nil
	})
	return s.Run(ctx, transport)
}

// hostOf is the host of an address for the log, or "" if it is not allowed: a
// bot may have put anything there.
func (d *Downloader) hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !d.hostAllowed(u.Host) {
		return ""
	}
	return u.Host
}

// reportProgress says every interval that the call goes on, until the function
// it returns is called. The hub ends a call that is silent for minutes.
func reportProgress(ctx context.Context, req *mcp.CallToolRequest, interval time.Duration) (stop func()) {
	token := req.Params.GetProgressToken()
	if token == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for n := 1; ; n++ {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				// The answer of the call is what counts, not this.
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(n), Message: "downloading"})
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
