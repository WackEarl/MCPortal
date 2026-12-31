package hub

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/omit"
)

// stageOmit leaves the fields of "omitResultFields" out of a result, by the
// rules that were in force when the call started. It saves tokens and protects
// nothing: a part that cannot be read stays as it is. Errors, the server's and
// MCPortal's own, stay whole. A note names what is missing, so that a bot does
// not take a field for empty and write it back that way. res is never changed;
// without a match it is returned as it is.
func stageOmit(c *callCtx, res *mcp.CallToolResult) *mcp.CallToolResult {
	if res == nil || res.IsError {
		return res
	}
	o := omit.New(c.info.Config.OmitFields(c.a.Tool))
	if o == nil {
		return res
	}
	out := *res
	out.Content = slices.Clone(res.Content)
	for i, item := range out.Content {
		if t, ok := item.(*mcp.TextContent); ok {
			if text, changed := o.Text(t.Text); changed {
				cp := *t
				cp.Text = text
				out.Content[i] = &cp
			}
		}
	}
	if res.StructuredContent != nil {
		if doc, err := json.Marshal(res.StructuredContent); err == nil {
			if data, changed := o.JSON(doc); changed {
				out.StructuredContent = json.RawMessage(data)
			}
		}
	}
	found := o.Found()
	if len(found) == 0 {
		return res
	}
	out.Content = append(out.Content, &mcp.TextContent{Text: "[MCPortal left out these fields of the result: " + strings.Join(found, ", ") + "]"})
	return &out
}
