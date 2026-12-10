// Package hub serves /hub: one stateless Streamable HTTP MCP endpoint with
// the meta-tools that list, describe, wake, sleep and call the upstream
// servers.
package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

// Backend is what the hub needs from the supervisor.
type Backend interface {
	List() []supervisor.Info
	Info(name string) (supervisor.Info, error)
	Tools(ctx context.Context, name string) ([]*mcp.Tool, error)
	Prewarm(ctx context.Context, name string) error
	Wake(ctx context.Context, name string) error
	Sleep(ctx context.Context, name string) error
	Call(ctx context.Context, name, tool string, args any) (*mcp.CallToolResult, error)
}

// Options configure the hub.
type Options struct {
	Logger  *slog.Logger
	Version string
	// MaxBodyBytes limits a request body (MCPORTAL_MAX_BODY_MB).
	MaxBodyBytes int64
}

// Hub is the /hub MCP server.
type Hub struct {
	b      Backend
	log    *slog.Logger
	server *mcp.Server
	opts   Options

	mu            sync.Mutex
	unlockVisible bool
}

// Names of the meta-tools.
const (
	ToolListServers   = "list_servers"
	ToolListTools     = "list_tools"
	ToolGetToolSchema = "get_tool_schema"
	ToolCallTool      = "call_tool"
	ToolWakeServer    = "wake_server"
	ToolSleepServer   = "sleep_server"
	ToolRequestUnlock = "request_unlock"
	ToolLockServer    = "lock_server"
)

// New returns a hub. request_unlock is only listed after SetUnlockVisible.
func New(b Backend, opts Options) *Hub {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	h := &Hub{b: b, log: opts.Logger, opts: opts}
	h.server = mcp.NewServer(&mcp.Implementation{Name: "mcportal", Version: opts.Version}, &mcp.ServerOptions{
		Instructions: "MCPortal bundles many MCP servers. Call list_servers, then list_tools and get_tool_schema, then call_tool.",
		Logger:       opts.Logger,
	})
	for _, t := range h.tools() {
		if t.tool.Name != ToolRequestUnlock {
			h.server.AddTool(t.tool, t.handler)
		}
	}
	return h
}

// SetUnlockVisible lists request_unlock only while at least one server has
// unlock settings.
func (h *Hub) SetUnlockVisible(visible bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if visible == h.unlockVisible {
		return
	}
	h.unlockVisible = visible
	if !visible {
		h.server.RemoveTools(ToolRequestUnlock)
		return
	}
	for _, t := range h.tools() {
		if t.tool.Name == ToolRequestUnlock {
			h.server.AddTool(t.tool, t.handler)
		}
	}
}

// Handler returns the HTTP handler for /hub: stateless Streamable HTTP, every
// request on its own.
func (h *Hub) Handler() http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return h.server }, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: h.opts.MaxBodyBytes,
		Logger:              h.log,
	})
}

type metaTool struct {
	tool    *mcp.Tool
	handler mcp.ToolHandler
}

func objectSchema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var (
	serverProp  = map[string]any{"type": "string", "description": "Server name from list_servers"}
	toolProp    = map[string]any{"type": "string", "description": "Tool name from list_tools"}
	readOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true}
	notReadOnly = &mcp.ToolAnnotations{}
)

func (h *Hub) tools() []metaTool {
	return []metaTool{
		{&mcp.Tool{Name: ToolListServers, Annotations: readOnly, InputSchema: objectSchema(map[string]any{}),
			Description: "List the MCP servers with status and tool count. Never starts anything."}, h.listServers},
		{&mcp.Tool{Name: ToolListTools, Annotations: readOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "List the tools of a server: names, one-line descriptions and annotations."}, h.listTools},
		{&mcp.Tool{Name: ToolGetToolSchema, Annotations: readOnly, InputSchema: objectSchema(map[string]any{"server": serverProp, "tool": toolProp}, "server", "tool"),
			Description: "Get the full description, input schema and output schema of one tool."}, h.getToolSchema},
		{&mcp.Tool{Name: ToolCallTool, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{
			"server": serverProp, "tool": toolProp,
			"arguments": map[string]any{"type": "object", "description": "Tool arguments matching its input schema"},
		}, "server", "tool"),
			Description: "Call a tool on one of the MCP servers. Arguments must match the schema from get_tool_schema."}, h.callTool},
		{&mcp.Tool{Name: ToolWakeServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "Start an on-demand server and wait until it is up (up to 2 minutes)."}, h.wakeServer},
		{&mcp.Tool{Name: ToolSleepServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "Stop a server now; it starts again on the next call."}, h.sleepServer},
		{&mcp.Tool{Name: ToolRequestUnlock, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{
			"server":  serverProp,
			"minutes": map[string]any{"type": "integer", "minimum": 0, "maximum": config.MaxUnlockMinutes, "description": "Duration; 0 means only the next call"},
			"tool":    toolProp,
		}, "server"),
			Description: "Ask the operator to unlock a locked server."}, h.requestUnlock},
		{&mcp.Tool{Name: ToolLockServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "End your own unlocks of a server. Never unlocks anything."}, h.lockServer},
	}
}

// result returns v both as structured content and as JSON text.
func result(v any) (*mcp.CallToolResult, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
		StructuredContent: json.RawMessage(data),
	}, nil
}

type args struct {
	Server    string          `json:"server"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments"`
	Minutes   *int            `json:"minutes"`
}

func parseArgs(req *mcp.CallToolRequest, needServer, needTool bool) (args, *toolError) {
	var a args
	if raw := req.Params.Arguments; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return a, errorf(CodeInvalidArguments, "arguments must be an object with the documented fields")
		}
	}
	if needServer && a.Server == "" {
		return a, errorf(CodeInvalidArguments, "missing \"server\"; call list_servers for the available servers")
	}
	if needTool && a.Tool == "" {
		return a, errorf(CodeInvalidArguments, "missing \"tool\"; call list_tools for the tools of the server")
	}
	if len(a.Arguments) > 0 && string(a.Arguments) != "null" && !strings.HasPrefix(strings.TrimSpace(string(a.Arguments)), "{") {
		return a, errorf(CodeInvalidArguments, "\"arguments\" must be an object")
	}
	return a, nil
}

// fail logs internal details and returns the mapped tool error.
func (h *Hub) fail(ctx context.Context, tool, server string, err error) (*mcp.CallToolResult, error) {
	te := mapError(ctx, server, err)
	h.log.Info("meta-tool failed", "tool", tool, "server", server, "code", string(te.code), "error", err.Error())
	return errorResult(te), nil
}

// serverInfo looks a server up and rejects servers with a config error.
func (h *Hub) serverInfo(name string) (supervisor.Info, error) {
	info, err := h.b.Info(name)
	if err != nil {
		return info, err
	}
	if info.Config.Error != "" {
		return info, supervisor.ErrConfig
	}
	return info, nil
}

type serverEntry struct {
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	Status        string     `json:"status"`
	ToolCount     *int       `json:"toolCount,omitempty"`
	Error         string     `json:"error,omitempty"`
	Locked        bool       `json:"locked,omitempty"`
	LockedTools   []string   `json:"lockedTools,omitempty"`
	UnlockedUntil *time.Time `json:"unlockedUntil,omitempty"`
}

func (h *Hub) listServers(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	servers := []serverEntry{}
	for _, info := range h.b.List() {
		cfg := info.Config
		e := serverEntry{Name: info.Name, Description: cfg.Description, Status: string(info.Status)}
		if e.Description == "" {
			e.Description = info.Name
		}
		if cfg.Error != "" {
			e.Error = cfg.Error
		} else if info.ToolsKnown {
			n := len(visibleTools(cfg, info.Tools))
			e.ToolCount = &n
		}
		if cfg.Unlock != nil {
			e.Locked = true
			e.LockedTools = cfg.Unlock.Tools
		}
		servers = append(servers, e)
	}
	return result(map[string]any{"servers": servers})
}

func visibleTools(cfg *config.Server, tools []*mcp.Tool) []*mcp.Tool {
	f := cfg.Filter()
	out := make([]*mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if f.Allowed(t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// oneLine returns the first line of s, at most 120 characters.
func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return truncate(strings.TrimSpace(s), 120)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

type toolEntry struct {
	Name            string               `json:"name"`
	Description     string               `json:"description,omitempty"`
	Annotations     *mcp.ToolAnnotations `json:"annotations,omitempty"`
	HasOutputSchema bool                 `json:"hasOutputSchema"`
	Locked          bool                 `json:"locked,omitempty"`
}

func (h *Hub) listTools(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	info, err := h.serverInfo(a.Server)
	if err != nil {
		return h.fail(ctx, ToolListTools, a.Server, err)
	}
	tools, err := h.b.Tools(ctx, a.Server)
	if err != nil {
		return h.fail(ctx, ToolListTools, a.Server, err)
	}
	if info.Status != supervisor.StatusUp && info.ToolsKnown {
		// Answered from the snapshot: start the server in the background so
		// that the expected call does not wait for it.
		if err := h.b.Prewarm(ctx, a.Server); err != nil {
			h.log.Debug("prewarm failed", "server", a.Server, "error", err.Error())
		}
	}
	entries := []toolEntry{}
	for _, t := range visibleTools(info.Config, tools) {
		entries = append(entries, toolEntry{
			Name: t.Name, Description: oneLine(t.Description), Annotations: t.Annotations,
			HasOutputSchema: t.OutputSchema != nil, Locked: info.Config.Locked(t.Name),
		})
	}
	return result(map[string]any{"server": a.Server, "tools": entries})
}

func (h *Hub) findTool(ctx context.Context, server, tool string) (supervisor.Info, *mcp.Tool, error) {
	info, err := h.serverInfo(server)
	if err != nil {
		return info, nil, err
	}
	if !info.Config.Filter().Allowed(tool) {
		return info, nil, unknownTool(server, tool)
	}
	tools, err := h.b.Tools(ctx, server)
	if err != nil {
		return info, nil, err
	}
	for _, t := range tools {
		if t.Name == tool {
			return info, t, nil
		}
	}
	return info, nil, unknownTool(server, tool)
}

func unknownTool(server, tool string) *toolError {
	return errorf(CodeUnknownTool, "server %q has no tool %q; call list_tools for its tools", server, tool)
}

func (h *Hub) getToolSchema(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, true)
	if te != nil {
		return errorResult(te), nil
	}
	info, t, err := h.findTool(ctx, a.Server, a.Tool)
	if err != nil {
		return h.fail(ctx, ToolGetToolSchema, a.Server, err)
	}
	return result(map[string]any{
		"server": a.Server, "name": t.Name, "title": t.Title, "description": t.Description,
		"inputSchema": t.InputSchema, "outputSchema": t.OutputSchema, "annotations": t.Annotations,
		"locked": info.Config.Locked(t.Name),
	})
}

// callTool follows the gate order: filter (unknown?) → unlock gate → wake →
// call. Authentication happens before the request reaches the hub.
func (h *Hub) callTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, true)
	if te != nil {
		return errorResult(te), nil
	}
	info, err := h.serverInfo(a.Server)
	if err != nil {
		return h.fail(ctx, ToolCallTool, a.Server, err)
	}
	// Filter before any wake: filtered tools do not exist for bots.
	if !info.Config.Filter().Allowed(a.Tool) {
		return errorResult(unknownTool(a.Server, a.Tool)), nil
	}
	if info.ToolsKnown && !hasTool(info.Tools, a.Tool) {
		return errorResult(unknownTool(a.Server, a.Tool)), nil
	}
	// Gate: until grants exist, locked tools stay closed (fail closed).
	if info.Config.Locked(a.Tool) {
		return errorResult(errorf(CodeLocked, "tool %q of server %q is locked and unlocking is not implemented in this version yet", a.Tool, a.Server)), nil
	}
	var callArgs any
	if len(a.Arguments) > 0 && string(a.Arguments) != "null" {
		callArgs = a.Arguments
	}
	res, err := h.b.Call(ctx, a.Server, a.Tool, callArgs)
	if err != nil {
		return h.fail(ctx, ToolCallTool, a.Server, err)
	}
	return res, nil
}

func hasTool(tools []*mcp.Tool, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func (h *Hub) wakeServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, err := h.serverInfo(a.Server); err != nil {
		return h.fail(ctx, ToolWakeServer, a.Server, err)
	}
	err := h.b.Wake(ctx, a.Server)
	switch {
	case err == nil:
	case isAlwaysRunning(err):
		return errorResult(errorf(CodeInvalidArguments, "server %q is always running; no wake needed, call its tools directly", a.Server)), nil
	default:
		return h.fail(ctx, ToolWakeServer, a.Server, err)
	}
	info, _ := h.b.Info(a.Server) // existence was checked above
	return result(map[string]any{"server": a.Server, "status": string(info.Status)})
}

func (h *Hub) sleepServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, err := h.serverInfo(a.Server); err != nil {
		return h.fail(ctx, ToolSleepServer, a.Server, err)
	}
	if err := h.b.Sleep(ctx, a.Server); err != nil {
		return h.fail(ctx, ToolSleepServer, a.Server, err)
	}
	info, _ := h.b.Info(a.Server) // existence was checked above
	return result(map[string]any{"server": a.Server, "status": string(info.Status)})
}

func (h *Hub) requestUnlock(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, err := h.serverInfo(a.Server); err != nil {
		return h.fail(ctx, ToolRequestUnlock, a.Server, err)
	}
	return errorResult(errorf(CodeNotImplemented, "unlocking is not implemented in this version yet")), nil
}

func (h *Hub) lockServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, err := h.serverInfo(a.Server); err != nil {
		return h.fail(ctx, ToolLockServer, a.Server, err)
	}
	return errorResult(errorf(CodeNotImplemented, "unlocking is not implemented in this version yet, so there is nothing to lock")), nil
}
