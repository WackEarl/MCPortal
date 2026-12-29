package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/secretscan"
)

// fileLink is what a bot gets in the place of binary data.
type fileLink struct {
	files.Ticket
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	MIMEType string `json:"mimeType,omitempty"`
}

// linkFiles replaces the binary data of a result by links, if the call asked
// for that. It is the last step: what the bot does not get makes no link. res
// is never changed.
func (h *Hub) linkFiles(ctx context.Context, c *callCtx, res *mcp.CallToolResult) *mcp.CallToolResult {
	if !c.links || res == nil {
		return res
	}
	var parts []binaryPart
	for i, item := range res.Content {
		if data := binaryData(item); len(data) > 0 {
			parts = append(parts, binaryPart{i, data})
		}
	}
	if len(parts) == 0 {
		return res
	}
	if len(parts) > files.MaxDownloads {
		return errorResult(linkError(files.ErrTooManyFiles, h.opts.Files.MaxFile()))
	}
	if withheld := h.scanLinked(ctx, c, parts); withheld != nil {
		return withheld
	}
	bot, _ := auth.Bot(ctx)
	content := slices.Clone(res.Content)
	tickets := make([]files.Ticket, 0, len(parts))
	refs := make([]fileref.Ref, 0, len(parts))
	fail := func(err error) *mcp.CallToolResult {
		for _, tk := range tickets {
			h.opts.Files.Revoke(tk)
		}
		return errorResult(linkError(err, h.opts.Files.MaxFile()))
	}
	for _, p := range parts {
		tk, ref, err := h.opts.Files.NewDownload(bot, p.data)
		if err != nil {
			return fail(err)
		}
		tickets, refs = append(tickets, tk), append(refs, ref)
		item, err := linkContent(content[p.index], fileLink{Ticket: tk, SHA256: ref.SHA256, Size: ref.Size})
		if err != nil {
			return fail(err)
		}
		content[p.index] = item
	}
	h.reportFiles(ctx, c, files.EventLinked, refs)
	out := *res
	out.Content = content
	return &out
}

// scanLinked looks for secrets in the binary data that is text: what the scan
// of the result leaves out, because a bot does not read base64, can be read from
// a file. It returns the answer in the place of a withheld result.
func (h *Hub) scanLinked(ctx context.Context, c *callCtx, parts []binaryPart) *mcp.CallToolResult {
	if c.resMode == config.ScanOff {
		return nil
	}
	var r secretscan.Result
	for _, p := range parts {
		if !utf8.Valid(p.data) {
			continue
		}
		r.Add(secretscan.ScanText(fmt.Sprintf("%s.content[%d]", DirectionResult, p.index), string(p.data)))
		if r.Scanned > maxResultScanBytes {
			r.Add(secretscan.Result{Count: 1, Findings: []secretscan.Finding{{Kind: secretscan.KindLimit, Path: DirectionResult}}})
			break
		}
	}
	return h.withhold(ctx, c.info, c.a, r, c.resMode)
}

// linkError tells the bot why it gets no links. The tool has run by then.
func linkError(err error, limit int64) *toolError {
	why := "there is no room for its files right now; download what is waiting or try again in a few minutes"
	switch {
	case errors.Is(err, files.ErrTooLarge):
		why = fmt.Sprintf("a file in it is larger than %d bytes", limit)
	case errors.Is(err, files.ErrTooManyFiles):
		why = fmt.Sprintf("more than %d files or %d bytes would wait for your download; download what is waiting or let it expire (%d minutes)",
			files.MaxDownloads, files.MaxDownloadFactor*limit, int(files.TokenTTL/time.Minute))
	}
	return errorf(CodeFileError, "the tool has already run, but its answer is not passed on: %s. Check the effect of the call before you repeat it", why)
}

// linkContent is the text item with link that takes the place of item.
func linkContent(item mcp.Content, link fileLink) (mcp.Content, error) {
	out := &mcp.TextContent{}
	switch v := item.(type) {
	case *mcp.ImageContent:
		link.MIMEType, out.Annotations, out.Meta = v.MIMEType, v.Annotations, v.Meta
	case *mcp.AudioContent:
		link.MIMEType, out.Annotations, out.Meta = v.MIMEType, v.Annotations, v.Meta
	case *mcp.EmbeddedResource:
		link.MIMEType, out.Annotations, out.Meta = v.Resource.MIMEType, v.Annotations, v.Meta
	}
	data, err := json.Marshal(link)
	if err != nil {
		return nil, err
	}
	out.Text = string(data)
	return out, nil
}
