// Package parity compares two hubs through their meta-tools: the previous
// hub that bots use today and MCPortal. It is the automated part of the
// migration checklist (docs/migration.md): same meta-tools with compatible
// arguments, same servers with the same locks, same tools, and the same
// outcome for a list of read calls.
package parity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/upstream"
)

// Level says how much a finding matters.
type Level int

// Diff findings break bots that move from the previous hub; Info findings
// are differences that bots do not depend on.
const (
	Same Level = iota
	Info
	Diff
)

func (l Level) String() string {
	switch l {
	case Same:
		return "same"
	case Info:
		return "info"
	default:
		return "DIFF"
	}
}

// Finding is one result of the comparison.
type Finding struct {
	Level  Level
	Area   string // "meta-tools", "servers", "tools <server>", "call <server>.<tool>"
	Detail string
}

// Endpoint is one hub.
type Endpoint struct {
	URL   string
	Token string // sent as "Authorization: Bearer <token>"
}

// Call is a read call that both hubs make; the results are compared.
type Call struct {
	Server    string         `json:"server"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// Options configure a comparison.
type Options struct {
	Previous, Next Endpoint
	// Calls are made on both hubs. Use read-only tools only.
	Calls []Call
	// AllTools compares the tools of every common server. Without it only
	// servers that are up on both hubs are compared, so that the comparison
	// starts nothing.
	AllTools bool
	// HTTPClient is used for both hubs; nil means http.DefaultClient.
	HTTPClient *http.Client
}

// Run connects to both hubs and compares them.
func Run(ctx context.Context, opts Options) ([]Finding, error) {
	prev, err := connect(ctx, opts.HTTPClient, opts.Previous)
	if err != nil {
		return nil, fmt.Errorf("previous hub: %w", err)
	}
	defer prev.Close()
	next, err := connect(ctx, opts.HTTPClient, opts.Next)
	if err != nil {
		return nil, fmt.Errorf("MCPortal: %w", err)
	}
	defer next.Close()

	c := &comparison{prev: prev, next: next}
	if err := c.metaTools(ctx); err != nil {
		return c.out, err
	}
	common, err := c.servers(ctx)
	if err != nil {
		return c.out, err
	}
	for _, s := range common {
		bothUp := s.prev.Status == "up" && s.next.Status == "up"
		if !opts.AllTools && !bothUp {
			continue
		}
		c.tools(ctx, s.name)
	}
	for _, call := range opts.Calls {
		c.call(ctx, call)
	}
	return c.out, nil
}

// Differs reports whether any finding is a Diff.
func Differs(fs []Finding) bool {
	return slices.ContainsFunc(fs, func(f Finding) bool { return f.Level == Diff })
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func connect(ctx context.Context, hc *http.Client, ep Endpoint) (*mcp.ClientSession, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcportal-parity", Version: "1"}, nil)
	withToken := *hc
	// bearer adds the token on every hop, so a redirect to another origin would
	// hand it to a third party.
	withToken.Transport = bearer{token: ep.Token, next: base}
	withToken.CheckRedirect = upstream.RefuseForeignRedirect
	return client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ep.URL, HTTPClient: &withToken, MaxRetries: -1}, nil)
}

type comparison struct {
	prev, next *mcp.ClientSession
	out        []Finding
}

func (c *comparison) add(l Level, area, format string, args ...any) {
	c.out = append(c.out, Finding{Level: l, Area: area, Detail: fmt.Sprintf(format, args...)})
}

// schemaArgs returns the properties and the required arguments of a tool.
func schemaArgs(t *mcp.Tool) (props map[string]bool, required []string) {
	props = map[string]bool{}
	b, err := json.Marshal(t.InputSchema)
	if err != nil {
		return props, nil
	}
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(b, &s) != nil {
		return props, nil
	}
	for k := range s.Properties {
		props[k] = true
	}
	return props, s.Required
}

func (c *comparison) metaTools(ctx context.Context) error {
	const area = "meta-tools"
	prev, err := c.prev.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("previous hub: tools/list: %w", err)
	}
	next, err := c.next.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("MCPortal: tools/list: %w", err)
	}
	nextByName := map[string]*mcp.Tool{}
	for _, t := range next.Tools {
		nextByName[t.Name] = t
	}
	prevNames := map[string]bool{}
	for _, pt := range prev.Tools {
		prevNames[pt.Name] = true
		nt, ok := nextByName[pt.Name]
		if !ok {
			c.add(Diff, area, "%s is missing", pt.Name)
			continue
		}
		pProps, pReq := schemaArgs(pt)
		nProps, nReq := schemaArgs(nt)
		var problems []string
		for _, k := range slices.Sorted(maps.Keys(pProps)) {
			if !nProps[k] {
				problems = append(problems, fmt.Sprintf("argument %q is gone", k))
			}
		}
		for _, k := range nReq {
			if !slices.Contains(pReq, k) {
				problems = append(problems, fmt.Sprintf("argument %q is now required", k))
			}
		}
		if len(problems) > 0 {
			c.add(Diff, area, "%s: %s", pt.Name, strings.Join(problems, "; "))
			continue
		}
		var extra []string
		for _, k := range slices.Sorted(maps.Keys(nProps)) {
			if !pProps[k] {
				extra = append(extra, k)
			}
		}
		if len(extra) > 0 {
			c.add(Info, area, "%s: new optional arguments %s", pt.Name, strings.Join(extra, ", "))
		} else {
			c.add(Same, area, "%s", pt.Name)
		}
	}
	for _, t := range next.Tools {
		if !prevNames[t.Name] {
			c.add(Info, area, "%s is new", t.Name)
		}
	}
	return nil
}

type serverEntry struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	ToolCount   *int     `json:"toolCount"`
	Locked      bool     `json:"locked"`
	LockedTools []string `json:"lockedTools"`
}

type serverPair struct {
	name       string
	prev, next serverEntry
}

// callJSON calls a meta-tool and decodes its answer: structuredContent, or
// else the JSON text of the first content. Meta-tools take a record, so
// without arguments an empty one is sent, never a JSON null.
func callJSON(ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err
	}
	if res.IsError {
		return errors.New(resultText(res))
	}
	return decodeResult(res, out)
}

func decodeResult(res *mcp.CallToolResult, out any) error {
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, out)
	}
	return json.Unmarshal([]byte(resultText(res)), out)
}

func resultText(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text
		}
	}
	return ""
}

func (c *comparison) servers(ctx context.Context) ([]serverPair, error) {
	const area = "servers"
	var prev, next struct {
		Servers []serverEntry `json:"servers"`
	}
	if err := callJSON(ctx, c.prev, "list_servers", nil, &prev); err != nil {
		return nil, fmt.Errorf("previous hub: list_servers: %w", err)
	}
	if err := callJSON(ctx, c.next, "list_servers", nil, &next); err != nil {
		return nil, fmt.Errorf("MCPortal: list_servers: %w", err)
	}
	nextByName := map[string]serverEntry{}
	for _, s := range next.Servers {
		nextByName[s.Name] = s
	}
	prevNames := map[string]bool{}
	var common []serverPair
	for _, p := range prev.Servers {
		prevNames[p.Name] = true
		n, ok := nextByName[p.Name]
		if !ok {
			c.add(Diff, area, "%s is missing", p.Name)
			continue
		}
		common = append(common, serverPair{name: p.Name, prev: p, next: n})
		var diffs, infos []string
		if p.Locked != n.Locked {
			diffs = append(diffs, fmt.Sprintf("locked %v, was %v", n.Locked, p.Locked))
		}
		if pl, nl := slices.Sorted(slices.Values(p.LockedTools)), slices.Sorted(slices.Values(n.LockedTools)); !slices.Equal(pl, nl) {
			diffs = append(diffs, fmt.Sprintf("locked tools %v, were %v", nl, pl))
		}
		if p.ToolCount != nil && n.ToolCount != nil && *p.ToolCount != *n.ToolCount {
			diffs = append(diffs, fmt.Sprintf("%d tools, were %d", *n.ToolCount, *p.ToolCount))
		}
		if p.ToolCount != nil && n.ToolCount == nil {
			infos = append(infos, "tool count unknown until its first start")
		}
		if p.Description != n.Description {
			infos = append(infos, fmt.Sprintf("description %q, was %q", n.Description, p.Description))
		}
		if p.Status != n.Status {
			infos = append(infos, fmt.Sprintf("status %s, is %s on the previous hub", n.Status, p.Status))
		}
		switch {
		case len(diffs) > 0:
			c.add(Diff, area, "%s: %s", p.Name, strings.Join(append(diffs, infos...), "; "))
		case len(infos) > 0:
			c.add(Info, area, "%s: %s", p.Name, strings.Join(infos, "; "))
		default:
			c.add(Same, area, "%s", p.Name)
		}
	}
	for _, s := range next.Servers {
		if !prevNames[s.Name] {
			c.add(Info, area, "%s is new", s.Name)
		}
	}
	return common, nil
}

type toolEntry struct {
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	Annotations     json.RawMessage `json:"annotations"`
	HasOutputSchema bool            `json:"hasOutputSchema"`
}

func (c *comparison) tools(ctx context.Context, server string) {
	area := "tools " + server
	var prev, next struct {
		Tools []toolEntry `json:"tools"`
	}
	args := map[string]any{"server": server}
	if err := callJSON(ctx, c.prev, "list_tools", args, &prev); err != nil {
		c.add(Info, area, "previous hub: %v", err)
		return
	}
	if err := callJSON(ctx, c.next, "list_tools", args, &next); err != nil {
		c.add(Diff, area, "MCPortal: %v", err)
		return
	}
	nextByName := map[string]toolEntry{}
	for _, t := range next.Tools {
		nextByName[t.Name] = t
	}
	var diffs, infos []string
	prevNames := map[string]bool{}
	for _, p := range prev.Tools {
		prevNames[p.Name] = true
		n, ok := nextByName[p.Name]
		switch {
		case !ok:
			diffs = append(diffs, p.Name+" is missing")
		case p.HasOutputSchema != n.HasOutputSchema:
			diffs = append(diffs, fmt.Sprintf("%s: hasOutputSchema %v, was %v", p.Name, n.HasOutputSchema, p.HasOutputSchema))
		case !sameAnnotations(p.Annotations, n.Annotations):
			diffs = append(diffs, p.Name+": other annotations")
		case p.Description != n.Description:
			infos = append(infos, p.Name+": other one-line description")
		}
	}
	for _, t := range next.Tools {
		if !prevNames[t.Name] {
			diffs = append(diffs, t.Name+" is new (check allowTools/denyTools)")
		}
	}
	switch {
	case len(diffs) > 0:
		c.add(Diff, area, "%s", strings.Join(append(diffs, infos...), "; "))
	case len(infos) > 0:
		c.add(Info, area, "%d tools; %s", len(prev.Tools), strings.Join(infos, "; "))
	default:
		c.add(Same, area, "%d tools", len(prev.Tools))
	}
}

// sameAnnotations compares the hints of two tools by meaning: a missing hint is
// the MCP default and the title does not count, because a hub may leave both
// out of its tool list. Annotations that cannot be read count as different.
func sameAnnotations(a, b json.RawMessage) bool {
	x, okA := hintsOf(a)
	y, okB := hintsOf(b)
	return okA && okB && x == y
}

type hints struct{ readOnly, destructive, idempotent, openWorld bool }

func hintsOf(raw json.RawMessage) (hints, bool) {
	var a mcp.ToolAnnotations
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return hints{}, false
	}
	return hints{
		readOnly:    a.ReadOnlyHint,
		destructive: a.DestructiveHint == nil || *a.DestructiveHint,
		idempotent:  a.IdempotentHint,
		openWorld:   a.OpenWorldHint == nil || *a.OpenWorldHint,
	}, true
}

func (c *comparison) call(ctx context.Context, call Call) {
	area := "call " + call.Server + "." + call.Tool
	args := map[string]any{"server": call.Server, "tool": call.Tool}
	if call.Arguments != nil {
		args["arguments"] = call.Arguments
	}
	prev, perr := c.prev.CallTool(ctx, &mcp.CallToolParams{Name: "call_tool", Arguments: args})
	next, nerr := c.next.CallTool(ctx, &mcp.CallToolParams{Name: "call_tool", Arguments: args})
	switch {
	case perr != nil || nerr != nil:
		c.add(Diff, area, "protocol error: previous hub %v, MCPortal %v", perr, nerr)
		return
	case prev.IsError != next.IsError:
		c.add(Diff, area, "isError %v (%s), was %v (%s)", next.IsError, short(resultText(next)), prev.IsError, short(resultText(prev)))
		return
	}
	pk, nk := structuredKeys(prev), structuredKeys(next)
	switch {
	case !slices.Equal(pk, nk):
		c.add(Diff, area, "structured fields %v, were %v", nk, pk)
	case resultText(prev) != resultText(next):
		c.add(Info, area, "same shape, other text (expected for changing data)")
	default:
		c.add(Same, area, "same result")
	}
}

func structuredKeys(res *mcp.CallToolResult) []string {
	m, ok := res.StructuredContent.(map[string]any)
	if !ok {
		return nil
	}
	return slices.Sorted(maps.Keys(m))
}

func short(s string) string {
	const n = 120
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
