package hub

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/download"
)

// fetchedTimeout bounds the writing of the audit entry for a loaded file.
const fetchedTimeout = 5 * time.Second

// FetchedFile is a file that a server of type "download" has loaded. Host is the
// one of the address that the bot gave; the rest of it is never reported, because
// signed addresses carry credentials there.
type FetchedFile struct {
	Bot, Server, Tool, Host, SHA256 string
	Size                            int64
}

// reportFetched reports the file that a successful call of a download server has
// loaded. res is the answer as the server sent it: the redaction may take the
// values out of it, and the scan may withhold it, but the file is there. A failed
// report is logged and nothing more.
func (h *Hub) reportFetched(ctx context.Context, c *callCtx, res *mcp.CallToolResult) {
	if c.info.Config.Kind != config.KindDownload || c.a.Tool != download.ToolName || res == nil || res.IsError {
		return
	}
	var file download.Result
	var in struct {
		URL string `json:"url"`
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	if err == nil {
		err = json.Unmarshal(c.a.Arguments, &in)
	}
	u, uerr := url.Parse(in.URL)
	if err != nil || uerr != nil {
		h.log.Error("the answer of a download server cannot be read, so its file is not in the audit log", "server", c.a.Server)
		return
	}
	bot, _ := auth.Bot(ctx)
	f := FetchedFile{Bot: bot, Server: c.a.Server, Tool: c.a.Tool, Host: u.Host, SHA256: file.SHA256, Size: file.Size}
	h.log.Info("file fetched", "bot", f.Bot, "server", f.Server, "tool", f.Tool, "host", f.Host, "sha256", f.SHA256, "bytes", f.Size)
	if h.opts.OnFetched == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fetchedTimeout)
	defer cancel()
	if err := h.opts.OnFetched(ctx, f); err != nil {
		h.log.Error("writing the audit log failed", "event", "file_fetched", "error", err.Error())
	}
}
