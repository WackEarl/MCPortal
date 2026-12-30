package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/secretscan"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// Directions of a SecretEvent: what was scanned.
const (
	// DirectionArguments is the arguments of a call_tool, on their way to the
	// server.
	DirectionArguments = "arguments"
	// DirectionResult is the result of a call_tool, on its way to the bot.
	DirectionResult = "result"
)

// SecretEvent describes one call_tool in which a secret was found (server
// field "secretScan"). It names kinds and positions, never a value, and no
// argument or result text. The fields Tool and the paths in Findings are plain
// identifiers (see package secretscan).
type SecretEvent struct {
	Bot, Server string
	// Tool is the tool of the call, or "" if the server does not list it (for
	// example because it has not been up yet).
	Tool string
	// Direction is DirectionArguments or DirectionResult.
	Direction string
	// Block is true if the call was refused or the result withheld, false if
	// it only warned.
	Block bool
	// Count is the number of findings; Findings lists the first of them.
	Count    int
	Findings []secretscan.Finding
}

// maxQuoted is how many positions an error message to the bot names.
const maxQuoted = 3

// secretEvent turns a finding into the event for the call of a.
func secretEvent(ctx context.Context, info supervisor.Info, a args, direction string, block bool, r secretscan.Result) SecretEvent {
	bot, _ := auth.Bot(ctx)
	// The tool is named only if the server lists it: the name is bot input, and
	// a made-up name must not become a key of the report's throttle or a line of
	// the audit log. (Before a server has been up, the name stays empty.)
	tool := ""
	if toolNamed(info.Tools, a.Tool) != nil {
		tool = a.Tool
	}
	return SecretEvent{Bot: bot, Server: info.Name, Tool: tool, Direction: direction, Block: block, Count: r.Count, Findings: r.Findings}
}

// reportSecret logs the finding and hands it to Options.OnSecret.
func (h *Hub) reportSecret(ctx context.Context, ev SecretEvent) {
	action := "warn"
	if ev.Block {
		action = "block"
	}
	kinds := make([]string, 0, len(ev.Findings))
	for _, f := range ev.Findings {
		kinds = append(kinds, f.Kind)
	}
	h.log.Warn("secret found in a call", "bot", ev.Bot, "server", ev.Server, "tool", ev.Tool,
		"direction", ev.Direction, "action", action, "findings", ev.Count, "kinds", strings.Join(distinct(kinds), ","))
	if h.opts.OnSecret != nil {
		h.opts.OnSecret(ctx, ev)
	}
}

func distinct(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// scanArguments looks for secrets in the arguments of a call that is about to
// be sent (and in the tool name, which a server whose tools are not known yet
// receives unchecked). A finding in a server that blocks answers with the
// error that refuses the call. For a server that warns it returns a function
// that reports the finding: the caller runs it when the call is sent, so a
// call that the limit or the unlock gate stops is not reported as sent. inFiles
// is what was found in the files that the arguments name.
func (h *Hub) scanArguments(ctx context.Context, info supervisor.Info, a args, mode config.ScanMode, inFiles secretscan.Result) (report func(), te *toolError) {
	r := secretscan.ScanJSON(DirectionArguments, a.Arguments)
	r.Add(secretscan.ScanText("tool", a.Tool))
	r.Add(inFiles)
	if r.Clean() {
		return nil, nil
	}
	ev := secretEvent(ctx, info, a, DirectionArguments, mode == config.ScanBlock, r)
	if mode != config.ScanBlock {
		return func() { h.reportSecret(ctx, ev) }, nil
	}
	h.reportSecret(ctx, ev)
	return nil, errorf(CodeSecretDetected,
		"the arguments contain what looks like a secret (%s); the call was not sent. Do not pass keys, tokens or passwords to server %q; if this is a false alarm, tell the operator",
		describeFindings(r, maxQuoted), a.Server)
}

// guardResult looks for secrets in what a tool answered. A server that blocks
// has the result replaced by an error (the tool has run by then); one that
// warns gets the result back unchanged.
func (h *Hub) guardResult(ctx context.Context, info supervisor.Info, a args, res *mcp.CallToolResult, mode config.ScanMode) *mcp.CallToolResult {
	if withheld := h.withhold(ctx, info, a, scanResult(res), mode); withheld != nil {
		return withheld
	}
	return res
}

// withhold reports what was found in a result and returns the error that takes
// its place, or nil if the bot gets the result.
func (h *Hub) withhold(ctx context.Context, info supervisor.Info, a args, r secretscan.Result, mode config.ScanMode) *mcp.CallToolResult {
	if r.Clean() {
		return nil
	}
	block := mode == config.ScanBlock
	h.reportSecret(ctx, secretEvent(ctx, info, a, DirectionResult, block, r))
	if !block {
		return nil
	}
	return errorResult(errorf(CodeSecretDetected,
		"the result of tool %q of server %q contains what looks like a secret (%s) and is withheld; the tool has already run. Tell the operator",
		shorten(a.Tool, maxTypedLen), a.Server, strings.Join(r.KindList(), ", ")))
}

// describeFindings names up to limit findings as "kind at position" for a
// message; the rest is counted.
func describeFindings(r secretscan.Result, limit int) string {
	var parts []string
	for i, f := range r.Findings {
		if i == limit {
			break
		}
		parts = append(parts, fmt.Sprintf("%s at %s", f.Kind, f.Path))
	}
	if more := r.Count - len(parts); more > 0 {
		parts = append(parts, fmt.Sprintf("and %d more", more))
	}
	return strings.Join(parts, ", ")
}

// maxResultScanBytes is how much text the scan of one result reads in all: each
// part has the limit of secretscan.MaxScanBytes, and a result of many parts
// the four-fold.
const maxResultScanBytes = 4 * secretscan.MaxScanBytes

// scanResult scans a result part by part: every content item, the structured
// content, the metadata and the rest of the fields, each as a document of its
// own. A part has its own limit, so that structuredContent, which often says
// the same as a text item, does not use up the limit of that item. The data of
// images, audio and binary resources is base64 that is not decoded: it is left
// out, so that a large screenshot is not a "scan-limit".
func scanResult(res *mcp.CallToolResult) secretscan.Result {
	var out secretscan.Result
	scan := func(root string, v any) {
		if out.Scanned > maxResultScanBytes || out.Count >= secretscan.MaxCount {
			return
		}
		data, err := json.Marshal(v)
		if err != nil {
			// A part that cannot be read cannot be called clean.
			out.Add(secretscan.Result{Count: 1, Findings: []secretscan.Finding{{Kind: secretscan.KindError, Path: root}}})
			return
		}
		out.Add(secretscan.ScanJSON(root, data))
		if out.Scanned > maxResultScanBytes {
			out.Add(secretscan.Result{Count: 1, Findings: []secretscan.Finding{{Kind: secretscan.KindLimit, Path: DirectionResult}}})
		}
	}
	for i, c := range res.Content {
		scan(fmt.Sprintf("%s.content[%d]", DirectionResult, i), withoutBinary(c))
	}
	if res.StructuredContent != nil {
		scan(DirectionResult+".structuredContent", res.StructuredContent)
	}
	if len(res.Meta) > 0 {
		scan(DirectionResult+"._meta", res.Meta)
	}
	// Whatever else the result carries (isError, fields that a later version of
	// the protocol adds): the result without the parts above.
	rest := *res
	rest.Content, rest.StructuredContent, rest.Meta = nil, nil, nil
	scan(DirectionResult, &rest)
	return out
}

// withoutBinary returns c without its binary data.
func withoutBinary(c mcp.Content) any {
	switch v := c.(type) {
	case *mcp.ImageContent:
		cp := *v
		cp.Data = nil
		return &cp
	case *mcp.AudioContent:
		cp := *v
		cp.Data = nil
		return &cp
	case *mcp.EmbeddedResource:
		if v.Resource != nil && v.Resource.Blob != nil {
			cp, res := *v, *v.Resource
			res.Blob = nil
			cp.Resource = &res
			return &cp
		}
	}
	return c
}
