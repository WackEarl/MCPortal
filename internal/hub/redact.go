package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/redact"
)

// errUnknownPart is a part of a result that nobody knows how to look at.
var errUnknownPart = errors.New("a kind of content that cannot be redacted")

// textWithheld stands in the place of an error text that cannot be redacted.
const textWithheld = "(text withheld, it could not be redacted)"

// redactorOf is the redactor for what the call has brought back ("redactResults"),
// nil if nothing is redacted. The rules from the start of the call and those in
// force now count together: a reload during the call must not let a value through,
// whichever way it changes them. A server that is gone or has a config error by
// now has only the former.
func (h *Hub) redactorOf(ctx context.Context, c *callCtx) *redact.Redactor {
	fields := c.info.Config.RedactFields(c.a.Tool)
	bot, _ := auth.Bot(ctx)
	if now, err := h.b.LookupFor(bot, c.a.Server); err == nil && now.Config.Error == "" {
		fields = append(fields, now.Config.RedactFields(c.a.Tool)...)
	}
	return redact.New(fields)
}

// stageRedact takes the values of the listed fields out of a result. A result with
// a part that cannot be looked at is withheld (fail closed). MCPortal's own errors
// pass: stageCall has redacted what the server said in them, and the rest, such as
// the link to an unlock request, is not the server's.
func (h *Hub) stageRedact(ctx context.Context, c *callCtx, res *mcp.CallToolResult) *mcp.CallToolResult {
	if c.redactor == nil || res == nil {
		return res
	}
	if _, own := res.StructuredContent.(errorPayload); own {
		return res
	}
	out, n, err := redactResult(c.redactor, res)
	if err != nil {
		bot, _ := auth.Bot(ctx)
		h.log.Warn("result withheld, it could not be redacted", "bot", bot, "server", c.a.Server, "tool", shorten(c.a.Tool, maxTypedLen), "reason", err.Error())
		return errorResult(errorf(CodeResultWithheld,
			"the result of tool %q of server %q is withheld, because its fields could not be redacted (%s); the tool has already run. Check the effect of the call before you repeat it; ask for less data or tell the operator",
			shorten(c.a.Tool, maxTypedLen), c.a.Server, err))
	}
	h.logRedacted(ctx, c.a.Server, c.a.Tool, n)
	return out
}

// logRedacted reports that n values were redacted, never which.
func (h *Hub) logRedacted(ctx context.Context, server, tool string, n int) {
	if n > 0 {
		bot, _ := auth.Bot(ctx)
		h.log.Info("fields redacted", "bot", bot, "server", server, "tool", shorten(tool, maxTypedLen), "count", n)
	}
}

// redactedError is an error with another text. The message of a server in it is
// redacted; for errors.Is it is still the error it stands for.
type redactedError struct {
	error
	text     string
	rejected *jsonrpc.Error // in the place of the one in error, if that has one
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.error }

// As hides the message of the server in the error behind it.
func (e *redactedError) As(target any) bool {
	t, ok := target.(**jsonrpc.Error)
	if ok && e.rejected != nil {
		*t = e.rejected
		return true
	}
	return false
}

// redactError redacts what a server said in err, before the text is cut for the
// bot and for the log.
func (h *Hub) redactError(ctx context.Context, server, tool string, r *redact.Redactor, err error) error {
	if _, own := errors.AsType[*toolError](err); r == nil || own {
		return err
	}
	n := 0
	clean := func(s string) string {
		out, hits, err := r.Text(s)
		if err != nil {
			return textWithheld
		}
		n = max(n, hits)
		return out
	}
	out := &redactedError{error: err, text: err.Error()}
	if je, ok := errors.AsType[*jsonrpc.Error](err); ok {
		// The message on its own may be JSON, which the whole text is not.
		out.rejected = &jsonrpc.Error{Code: je.Code, Message: clean(je.Message)}
		if je.Message != "" {
			out.text = strings.ReplaceAll(out.text, je.Message, out.rejected.Message)
		}
	}
	out.text = clean(out.text)
	h.logRedacted(ctx, server, tool, n)
	return out
}

// redactResult redacts every part of a result that can hold text and says how many
// values it took out. res is never changed; without a match it is returned as it
// is.
func redactResult(r *redact.Redactor, res *mcp.CallToolResult) (*mcp.CallToolResult, int, error) {
	if len(res.InputRequests) > 0 || res.RequestState != "" {
		return nil, 0, errUnknownPart
	}
	p := &partRedactor{r: r}
	out := *res
	out.Content = slices.Clone(res.Content)
	for i, item := range out.Content {
		out.Content[i] = p.content(item)
	}
	if res.StructuredContent != nil {
		if data := p.json(res.StructuredContent); data != nil {
			out.StructuredContent = json.RawMessage(data)
		}
	}
	p.meta(&out.Meta)
	if p.err != nil {
		return nil, 0, p.err
	}
	if p.n == 0 {
		return res, 0, nil
	}
	return &out, p.n, nil
}

// partRedactor redacts the parts of a result. It counts the values and keeps the
// first error; the parts are of no use then.
type partRedactor struct {
	r   *redact.Redactor
	n   int
	err error
}

func (p *partRedactor) add(n int, err error) {
	p.n += n
	if p.err == nil {
		p.err = err
	}
}

func (p *partRedactor) text(s *string) {
	out, n, err := p.r.Text(*s)
	p.add(n, err)
	*s = out
}

// data redacts binary data that is text: a bot can get it as a file and read it
// (filesAsLinks). Other data stays as it is, whatever its size.
func (p *partRedactor) data(b *[]byte) {
	if !utf8.Valid(*b) {
		return
	}
	out, n, err := p.r.Text(string(*b))
	p.add(n, err)
	if n > 0 {
		*b = []byte(out)
	}
}

// json returns v as redacted JSON, nil if there is nothing to redact.
func (p *partRedactor) json(v any) []byte {
	doc, err := json.Marshal(v)
	if err != nil {
		p.add(0, redact.ErrInvalid)
		return nil
	}
	out, n, err := p.r.JSON(doc)
	p.add(n, err)
	if n == 0 {
		return nil
	}
	return out
}

func (p *partRedactor) meta(m *mcp.Meta) {
	if len(*m) == 0 {
		return
	}
	data := p.json(*m)
	if data == nil {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out mcp.Meta
	if dec.Decode(&out) != nil {
		p.add(0, redact.ErrInvalid)
	}
	*m = out
}

func (p *partRedactor) annotations(a **mcp.Annotations) {
	if *a == nil {
		return
	}
	cp := **a
	p.text(&cp.LastModified)
	cp.Audience = slices.Clone(cp.Audience)
	for i, role := range cp.Audience {
		s := string(role)
		p.text(&s)
		cp.Audience[i] = mcp.Role(s)
	}
	*a = &cp
}

// content returns a redacted copy of item. A kind that is not listed is an error:
// it may hold text that nobody looks at.
func (p *partRedactor) content(item mcp.Content) mcp.Content {
	switch v := item.(type) {
	case *mcp.TextContent:
		cp := *v
		p.text(&cp.Text)
		p.annotations(&cp.Annotations)
		p.meta(&cp.Meta)
		return &cp
	case *mcp.ImageContent:
		cp := *v
		p.data(&cp.Data)
		p.text(&cp.MIMEType)
		p.annotations(&cp.Annotations)
		p.meta(&cp.Meta)
		return &cp
	case *mcp.AudioContent:
		cp := *v
		p.data(&cp.Data)
		p.text(&cp.MIMEType)
		p.annotations(&cp.Annotations)
		p.meta(&cp.Meta)
		return &cp
	case *mcp.ResourceLink:
		cp := *v
		for _, s := range []*string{&cp.URI, &cp.Name, &cp.Title, &cp.Description, &cp.MIMEType} {
			p.text(s)
		}
		cp.Icons = slices.Clone(cp.Icons)
		for i := range cp.Icons {
			icon := &cp.Icons[i]
			theme := string(icon.Theme)
			icon.Sizes = slices.Clone(icon.Sizes)
			for j := range icon.Sizes {
				p.text(&icon.Sizes[j])
			}
			for _, s := range []*string{&icon.Source, &icon.MIMEType, &theme} {
				p.text(s)
			}
			icon.Theme = mcp.IconTheme(theme)
		}
		p.annotations(&cp.Annotations)
		p.meta(&cp.Meta)
		return &cp
	case *mcp.EmbeddedResource:
		cp := *v
		if v.Resource != nil {
			res := *v.Resource
			for _, s := range []*string{&res.URI, &res.MIMEType, &res.Text} {
				p.text(s)
			}
			p.data(&res.Blob)
			p.meta(&res.Meta)
			cp.Resource = &res
		}
		p.annotations(&cp.Annotations)
		p.meta(&cp.Meta)
		return &cp
	}
	p.add(0, errUnknownPart)
	return item
}
