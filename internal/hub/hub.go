// Package hub serves /hub: one stateless Streamable HTTP MCP endpoint with
// the meta-tools that list, describe, wake, sleep and call the upstream
// servers.
package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/argrules"
	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/ratelimit"
	"github.com/WackEarl/mcportal/internal/secretscan"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/toolfilter"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// Backend is what the hub needs from the supervisor.
type Backend interface {
	// ListFor, InfoFor and LookupFor are as bot sees the servers: a server with
	// bot variables has the state of the instance of that bot.
	ListFor(bot string) []supervisor.Info
	InfoFor(bot, name string) (supervisor.Info, error)
	// LookupFor is InfoFor without memory and CPU use: it is no status request.
	LookupFor(bot, name string) (supervisor.Info, error)
	Tools(ctx context.Context, name string) ([]*mcp.Tool, error)
	Prewarm(ctx context.Context, name string) error
	Wake(ctx context.Context, name string) error
	Sleep(ctx context.Context, name string) error
	Call(ctx context.Context, name, tool string, args any) (*mcp.CallToolResult, error)
}

// Unlocker is what the hub needs from the unlock service.
type Unlocker interface {
	Admit(ctx context.Context, c unlock.Call) (unlock.Admission, error)
	// Check says whether a call may pass without using up a single-call
	// grant; Admit uses it up.
	Check(ctx context.Context, c unlock.Call) (unlock.Admission, error)
	RequestUnlock(ctx context.Context, a unlock.Ask) (unlock.Status, error)
	Lock(ctx context.Context, bot, server string) (int, error)
	Windows(ctx context.Context, bot, server string) ([]store.ToolWindow, error)
	// UnlockedUntil returns the end of the bot's time window for a tool. Unlike
	// Check it writes nothing.
	UnlockedUntil(ctx context.Context, bot, server, tool string) (time.Time, bool, error)
}

// Options configure the hub.
type Options struct {
	// Unlocker decides about locked tools. Without it locked tools stay
	// closed.
	Unlocker Unlocker
	Logger   *slog.Logger
	Version  string
	// MaxBodyBytes limits a request body (MCPORTAL_MAX_BODY_MB).
	MaxBodyBytes int64
	// UnlockPage returns the link to a request on the password page, or
	// "" if the page is off.
	UnlockPage func(ctx context.Context, requestID string) string
	// OnCall, if set, is told about every finished call_tool. It runs on the
	// request's goroutine and must be fast and must not block.
	OnCall func(CallEvent)
	// Now is the clock of the call limits (time.Now if nil).
	Now func() time.Time
	// OnSecret, if set, is told about every call_tool in which a server with
	// "secretScan" found a secret (see SecretEvent). It runs on the request's
	// goroutine and must be fast. It is a notification: refusing a call or
	// withholding a result does not depend on it.
	OnSecret func(context.Context, SecretEvent)
	// Files transfers files over links (create_upload, references in the
	// arguments, filesAsLinks). Nil: off, and none of it exists.
	Files *files.Store
	// OnFetched, if set, is told about every file that a server of type
	// "download" has loaded. It does not depend on Files. An error is logged and
	// does not change the answer of the call.
	OnFetched func(context.Context, FetchedFile) error
}

// CallEvent describes one finished call_tool for metrics. Its fields come
// from small, known sets: Server is a configured server or "unknown", Tool
// a tool of that server or "unknown", Outcome "ok", "tool_error" (the
// upstream tool reported an error), "denied" (the server is not on the bot's
// list) or one of the error codes. It never contains arguments, results,
// tokens or bot names.
type CallEvent struct {
	Server, Tool, Outcome string
	Duration              time.Duration
}

// Label values for things that are not a configured server or tool.
const (
	LabelUnknown     = "unknown"
	OutcomeOK        = "ok"
	OutcomeToolError = "tool_error"
	OutcomeDenied    = "denied"
)

// Hub is the /hub MCP server.
type Hub struct {
	b      Backend
	log    *slog.Logger
	server *mcp.Server
	opts   Options

	access  atomic.Pointer[accessState] // never nil
	schemas schemaCache
	// limits counts the calls of tools that have a call limit. It lives as
	// long as the hub: a config reload keeps it, a restart empties it.
	limits *ratelimit.Limiter
	// fileSlots bounds the calls with files that run at the same time.
	fileSlots fileSlots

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
	ToolCreateUpload  = "create_upload"
)

// New returns a hub. request_unlock is only listed after SetUnlockVisible.
func New(b Backend, opts Options) *Hub {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	h := &Hub{b: b, log: opts.Logger, opts: opts, limits: ratelimit.New(opts.Now)}
	h.SetAccess(nil)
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
	return keepRequest(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return h.server }, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: h.opts.MaxBodyBytes,
		Logger:              h.log,
	}))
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

// metaAlwaysLoad is the _meta key of a tool that a client should load at the
// start of a session instead of looking it up first. Clients that do not know
// it ignore it.
const metaAlwaysLoad = "anthropic/alwaysLoad"

func (h *Hub) tools() []metaTool {
	alwaysLoad := mcp.Meta{metaAlwaysLoad: true}
	callProps := map[string]any{
		"server": serverProp, "tool": toolProp,
		"arguments": map[string]any{"type": "object", "description": "Tool arguments matching its input schema"},
	}
	callDescription := "Call a tool on one of the MCP servers. Arguments must match the schema from get_tool_schema."
	var fileTools []metaTool
	if h.opts.Files != nil {
		callProps["filesAsLinks"] = map[string]any{"type": "boolean", "description": "Answer with download links instead of base64 for images, audio and binary files"}
		callDescription += " To pass a file as base64, upload it with create_upload and use the returned file value as the whole string."
		fileTools = []metaTool{{&mcp.Tool{Name: ToolCreateUpload, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{}),
			Description: "Get a one-time link to upload a file with curl. The upload answers with a file value; put it into the arguments of call_tool where a tool takes base64, and MCPortal sends the content of the file instead."}, h.createUpload}}
	}
	return append([]metaTool{
		{&mcp.Tool{Name: ToolListServers, Meta: alwaysLoad, Annotations: readOnly, InputSchema: objectSchema(map[string]any{}),
			Description: "List the MCP servers with status and tool count. Never starts anything."}, h.listServers},
		{&mcp.Tool{Name: ToolListTools, Meta: alwaysLoad, Annotations: readOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "List the tools of a server: names, one-line descriptions and annotations."}, h.listTools},
		{&mcp.Tool{Name: ToolGetToolSchema, Meta: alwaysLoad, Annotations: readOnly, InputSchema: objectSchema(map[string]any{"server": serverProp, "tool": toolProp}, "server", "tool"),
			Description: "Get the full description, input schema and output schema of one tool."}, h.getToolSchema},
		{&mcp.Tool{Name: ToolCallTool, Meta: alwaysLoad, Annotations: notReadOnly, InputSchema: objectSchema(callProps, "server", "tool"),
			Description: callDescription}, h.callTool},
		{&mcp.Tool{Name: ToolWakeServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "Start an on-demand server and wait until it is up (up to 2 minutes)."}, h.wakeServer},
		{&mcp.Tool{Name: ToolSleepServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "Stop a server now; it starts again on the next call."}, h.sleepServer},
		{&mcp.Tool{Name: ToolRequestUnlock, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{
			"server":  serverProp,
			"minutes": map[string]any{"type": "integer", "minimum": 0, "maximum": config.MaxUnlockMinutes, "description": "Duration; 0 means only the next call"},
			"tool":    toolProp,
			"tools":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": config.MaxUnlockTools, "description": "Instead of tool: the names of several locked tools of the server, for one approval"},
			"reason":  map[string]any{"type": "string", "maxLength": unlock.MaxReasonRunes, "description": "Optional: what you need the unlock for, one short line. The operator sees it marked as written by the bot"},
		}, "server"),
			Description: "Ask the operator to unlock one locked tool of a server for some minutes, or several with one request: give tool or tools. The unlock covers the named tools and no other, and the operator approves all of them or none. Answers with a code to tell the operator. A locked call without unlock creates a request for exactly that call."}, h.requestUnlock},
		{&mcp.Tool{Name: ToolLockServer, Annotations: notReadOnly, InputSchema: objectSchema(map[string]any{"server": serverProp}, "server"),
			Description: "End your own unlocks of a server. Never unlocks anything."}, h.lockServer},
	}, fileTools...)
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
	Tools     []string        `json:"tools"` // request_unlock only
	Arguments json.RawMessage `json:"arguments"`
	Minutes   *int            `json:"minutes"`
	Reason    string          `json:"reason"`
	// FilesAsLinks is read by stageFiles only: without file links it is an
	// unknown field like any other.
	FilesAsLinks json.RawMessage `json:"filesAsLinks"`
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

// maxLoggedError caps (in characters) the error text of a failed meta-tool in
// the log: an upstream error can carry a whole response body.
const maxLoggedError = 500

// maxScannedError is how many bytes of an error text are scanned for a secret
// before the text is logged (cut to maxLoggedError characters).
const maxScannedError = 64 << 10

// fail logs internal details and returns the mapped tool error. The server
// name is bot input (an unknown one is not bounded by anything), so the log
// gets it cut like the message does.
func (h *Hub) fail(ctx context.Context, tool, server string, err error) (*mcp.CallToolResult, error) {
	return h.failResult(ctx, tool, server, err), nil
}

// failResult is fail for the callers that have no error to return (the stages
// of call_tool): the logged, mapped tool error.
func (h *Hub) failResult(ctx context.Context, tool, server string, err error) *mcp.CallToolResult {
	return errorResult(h.failError(ctx, tool, server, err))
}

// failError maps err like failResult and logs it, for a caller that adds to the
// answer.
func (h *Hub) failError(ctx context.Context, tool, server string, err error) *toolError {
	te := mapError(ctx, server, err)
	h.log.Info("meta-tool failed", "tool", tool, "server", shorten(server, maxTypedLen), "code", string(te.code), "error", loggedError(err))
	return te
}

// loggedError is the error text for the log: cut to maxLoggedError characters,
// or, if it looks like it carries a secret (an upstream error can quote what it
// was sent), only the kinds that were found. Server or not, scan or not: a
// secret does not belong in a log line.
func loggedError(err error) string {
	text := err.Error()
	// An error can be as long as a response body; the log line is cut to
	// maxLoggedError characters, so what is looked at is a generous multiple of
	// that, not all of it.
	if r := secretscan.ScanText("error", text[:min(len(text), maxScannedError)]); !r.Clean() {
		return "(text withheld, it looks like it contains a secret: " + strings.Join(r.KindList(), ", ") + ")"
	}
	return truncate(text, maxLoggedError)
}

// accessState are the access lists in force. It is never changed, and every
// change of the lists stores a new one: as long as the pointer is the same, the
// lists are.
type accessState struct {
	// lists must all allow a server or tool: one, or during a reload the
	// previous and the new one.
	lists []*config.Access
}

// SetAccess replaces the per-bot access lists (the "bots" part of the
// config). It takes effect for the next request; a nil value allows
// everything. A reload calls it once the servers have their new settings (see
// NarrowAccess).
func (h *Hub) SetAccess(a *config.Access) {
	h.access.Store(&accessState{lists: []*config.Access{a}})
}

// NarrowAccess begins a reload: until SetAccess a bot may use only what both
// the lists in force and a allow. What a takes away is gone at once; what it
// adds waits until the servers have their new settings, so that no list is
// ever combined with the server settings of the other config.
func (h *Hub) NarrowAccess(a *config.Access) {
	h.access.Store(&accessState{lists: append(slices.Clone(h.access.Load().lists), a)})
}

// Allows reports whether bot may use server, by the access lists in force.
// Other endpoints that show servers to a bot use it, so that they show what the
// hub shows.
func (h *Hub) Allows(bot, server string) bool { return h.access.Load().allows(bot, server) }

func (s *accessState) allows(bot, server string) bool {
	return !slices.ContainsFunc(s.lists, func(a *config.Access) bool { return !a.Allows(bot, server) })
}

// tools is what the access lists let through of the tools of server for bot;
// nil if they hide none.
func (s *accessState) tools(bot, server string) *toolfilter.Filter {
	var f *toolfilter.Filter
	for _, a := range s.lists {
		f = f.And(a.Tools(bot, server))
	}
	return f
}

// allowed reports whether the bot of ctx may use server. A request without a
// bot (which the authentication in front of the hub never lets through) is
// not restricted.
func (s *accessState) allowed(ctx context.Context, server string) bool {
	bot, ok := auth.Bot(ctx)
	if !ok {
		return true
	}
	return s.allows(bot, server)
}

// withAccess runs read, which reads the settings of servers, and returns the
// access lists they go with: those in force before and after it. If a reload
// changed them meanwhile, read runs again. It takes no lock, because read may
// read the database.
func (h *Hub) withAccess(read func()) *accessState {
	for {
		acc := h.access.Load()
		read()
		if h.access.Load() == acc {
			return acc
		}
	}
}

// toolFilter is the filter of the tools of server for the calling bot: what the
// server's own allowTools/denyTools let through and, for a bot with "tools" in
// its entry of "bots", what that lets through as well. Every place that shows
// or accepts a tool name uses it, so a tool that is hidden from the bot does not
// exist for it anywhere: not in a list, a count, a suggestion, a schema, an
// unlock request or a call. cfg and s belong together (see withAccess).
func (s *accessState) toolFilter(ctx context.Context, cfg *config.Server, server string) *toolfilter.Filter {
	f := cfg.Filter()
	if bot, ok := auth.Bot(ctx); ok {
		f = f.And(s.tools(bot, server))
	}
	return f
}

// serverInfo looks a server up and rejects servers with a config error and
// servers the bot may not use. A server that is not on the bot's list is
// reported exactly like one that does not exist, so that the list cannot be
// used to find out which servers exist. The access lists are the ones that go
// with the info: the caller filters the tools with them.
func (h *Hub) serverInfo(ctx context.Context, name string) (supervisor.Info, *accessState, error) {
	r, err := h.resolveServer(ctx, name)
	if !r.listed {
		return supervisor.Info{}, r.access, err
	}
	return r.info, r.access, err
}

// resolved is a server as resolveServer found it: found says that the server
// exists, listed that the bot may use it, and access are the access lists that
// go with info.
type resolved struct {
	info          supervisor.Info
	access        *accessState
	found, listed bool
}

// resolveServer is serverInfo with what the call event needs to label the
// call. A server that exists but is not on the list answers like one that does
// not exist (the error), and found tells only the operator's metrics apart.
func (h *Hub) resolveServer(ctx context.Context, name string) (r resolved, err error) {
	// A lookup, not a status request: wake_server and sleep_server read the
	// status again for their answer, and a sample here would make that
	// second reading less than half a second later, without cpuPercent.
	bot, _ := auth.Bot(ctx)
	r.access = h.withAccess(func() { r.info, err = h.b.LookupFor(bot, name) })
	r.found = err == nil
	r.listed = r.access.allowed(ctx, name)
	switch {
	case !r.listed:
		h.log.Info("server is not on the bot's list", "bot", bot, "server", shorten(name, maxTypedLen))
		return r, supervisor.ErrUnknownServer
	case err != nil:
		return r, err
	case r.info.Config.Error != "":
		return r, supervisor.ErrConfig
	}
	return r, nil
}

// unlockedTool is a tool with an active time window of the calling bot.
type unlockedTool struct {
	Tool          string    `json:"tool"`
	UnlockedUntil time.Time `json:"unlockedUntil"`
}

type serverEntry struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	// PerBot is set for a server with bot variables: it has one instance per bot
	// (or per group of bots with the same values), and status is the one of the
	// calling bot.
	PerBot      bool     `json:"perBot,omitempty"`
	MemoryBytes *int64   `json:"memoryBytes,omitempty"`
	CPUPercent  *float64 `json:"cpuPercent,omitempty"`
	ToolCount   *int     `json:"toolCount,omitempty"`
	Error       string   `json:"error,omitempty"`
	// Pinned is set for a server with tool pinning: only tools the operator
	// approved are listed. PendingTools is how many tools wait for an approval
	// (new ones, which are not listed, and changed ones, which are listed as
	// approved); tell the operator.
	Pinned       bool     `json:"pinned,omitempty"`
	PendingTools int      `json:"pendingTools,omitempty"`
	Locked       bool     `json:"locked,omitempty"`
	LockedTools  []string `json:"lockedTools,omitempty"`
	// ArgumentLockedTools are the tool patterns of the unlock rules: calls of
	// these tools are locked if their arguments match (list_tools says how).
	ArgumentLockedTools []string `json:"argumentLockedTools,omitempty"`
	// LockedUnlessReadOnly is set if the server also locks every tool that
	// it does not report as read-only; list_tools says which tools that are.
	LockedUnlessReadOnly bool `json:"lockedUnlessReadOnly,omitempty"`
	// UnlockedTools are the tools the calling bot holds a time window for.
	UnlockedTools []unlockedTool `json:"unlockedTools,omitempty"`
}

func (h *Hub) listServers(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	bot, _ := auth.Bot(ctx)
	servers := []serverEntry{}
	var infos []supervisor.Info
	acc := h.withAccess(func() { infos = h.b.ListFor(bot) })
	for _, info := range infos {
		if !acc.allowed(ctx, info.Name) {
			continue
		}
		cfg := info.Config
		e := serverEntry{Name: info.Name, Description: cfg.Description, PerBot: cfg.PerBot, Status: string(info.Status), MemoryBytes: info.MemoryBytes, CPUPercent: info.CPUPercent}
		if e.Description == "" {
			e.Description = info.Name
		}
		if cfg.Error != "" {
			e.Error = cfg.Error
		} else if info.ToolsKnown {
			n := len(visibleTools(acc.toolFilter(ctx, cfg, info.Name), info.Tools))
			e.ToolCount = &n
		}
		if info.Pins != nil {
			e.Pinned = true
			e.PendingTools = pendingTools(acc.toolFilter(ctx, cfg, info.Name), info)
			if info.Pins.Unreadable && e.Error == "" {
				e.Error = "the approved tools cannot be read, so no tool is served; tell the operator"
			}
		}
		if cfg.Unlock != nil {
			e.Locked = true
			e.LockedTools = visiblePatterns(ctx, acc, info, cfg.Unlock.Tools)
			e.ArgumentLockedTools = visiblePatterns(ctx, acc, info, ruleTools(cfg.Unlock.Rules))
			e.LockedUnlessReadOnly = cfg.Unlock.LockUnlessReadOnly
			if h.opts.Unlocker != nil && bot != "" {
				windows, err := h.opts.Unlocker.Windows(ctx, bot, info.Name)
				if err != nil {
					h.log.Error("reading grants failed", "server", info.Name, "error", err.Error())
				}
				f := acc.toolFilter(ctx, cfg, info.Name)
				for _, w := range windows {
					// A window for a tool that is hidden from the bot (a filter
					// added by a reload) is not shown: the tool does not exist
					// for it.
					if !f.Allowed(w.Tool) {
						continue
					}
					e.UnlockedTools = append(e.UnlockedTools, unlockedTool{Tool: w.Tool, UnlockedUntil: w.Until.UTC()})
				}
			}
		}
		servers = append(servers, e)
	}
	return result(map[string]any{"servers": servers})
}

// pendingTools counts the tools of a pinned server that wait for an approval and
// that the calling bot could use: a tool that its filter f hides does not exist
// for it, so it is not counted either.
func pendingTools(f *toolfilter.Filter, info supervisor.Info) int {
	n := 0
	for _, name := range slices.Concat(info.Pins.New, info.Pins.Changed) {
		if f.Allowed(name) {
			n++
		}
	}
	return n
}

// ruleTools are the tool patterns of the rules, each once.
func ruleTools(rules []argrules.Rule) []string {
	var out []string
	for i := range rules {
		for _, p := range rules[i].Tools {
			if !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// visiblePatterns are the given unlock patterns of the server (the locked tools
// or the tools of its rules) as the calling bot may read them. Where tools are
// hidden from the bot (by the server's own allowTools/denyTools or by the bot's
// own filter) they are cut down to the patterns that match a tool the bot can
// see, because a pattern (or an exact name) of a hidden tool would tell it that
// the tool exists. If the tools are not known yet, none is named.
func visiblePatterns(ctx context.Context, acc *accessState, info supervisor.Info, patterns []string) []string {
	bot, _ := auth.Bot(ctx)
	cfg := info.Config
	if len(cfg.AllowTools) == 0 && len(cfg.DenyTools) == 0 && acc.tools(bot, info.Name) == nil {
		return patterns // nothing is hidden on this server for this bot
	}
	if !info.ToolsKnown {
		return nil
	}
	visible := visibleTools(acc.toolFilter(ctx, cfg, info.Name), info.Tools)
	var out []string
	for _, p := range patterns {
		if slices.ContainsFunc(visible, func(t *mcp.Tool) bool { return toolfilter.Match(p, t.Name) }) {
			out = append(out, p)
		}
	}
	return out
}

func visibleTools(f *toolfilter.Filter, tools []*mcp.Tool) []*mcp.Tool {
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

// truncate cuts s to at most n characters (runes), the last one being the
// ellipsis that marks a cut. It walks the string once and slices by byte
// index, so a huge s is not copied.
func truncate(s string, n int) string {
	cut, count := 0, 0
	for i := range s {
		if count == n-1 {
			cut = i
		}
		if count == n {
			return s[:cut] + "…"
		}
		count++
	}
	return s
}

type toolEntry struct {
	Name            string       `json:"name"`
	Description     string       `json:"description,omitempty"`
	Annotations     *listedHints `json:"annotations,omitempty"`
	HasOutputSchema bool         `json:"hasOutputSchema,omitempty"`
	Locked          bool         `json:"locked,omitempty"`
	// LockedWhen says which calls of a tool that is not locked for every call
	// are locked, by the unlock rules of the server that are about it: the
	// conditions on the arguments, in words.
	LockedWhen []string `json:"lockedWhen,omitempty"`
	// ChangePending is set if the server changed the tool after the operator
	// approved it: what is shown is the approved definition, the new one waits.
	ChangePending bool `json:"changePending,omitempty"`
}

// listedHints are the annotations as list_tools sends them: only the hints that
// differ from the MCP default, and no title. get_tool_schema shows them all.
type listedHints struct {
	ReadOnlyHint    bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

// hintsToList returns nil if nothing differs from the defaults. It only reads a:
// the annotations belong to the supervisor, locks and pins depend on them.
func hintsToList(a *mcp.ToolAnnotations) *listedHints {
	if a == nil {
		return nil
	}
	out := listedHints{ReadOnlyHint: a.ReadOnlyHint, IdempotentHint: a.IdempotentHint}
	// destructiveHint: true is the default, but next to readOnlyHint: true it
	// is a contradiction that explains why lockUnlessReadOnly locks the tool.
	if d := a.DestructiveHint; d != nil && (!*d || a.ReadOnlyHint) {
		out.DestructiveHint = d
	}
	if o := a.OpenWorldHint; o != nil && !*o {
		out.OpenWorldHint = o
	}
	if out == (listedHints{}) {
		return nil
	}
	return &out
}

func (h *Hub) listTools(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	info, acc, err := h.serverInfo(ctx, a.Server)
	if err != nil {
		return h.fail(ctx, ToolListTools, a.Server, err)
	}
	tools, err := h.b.Tools(ctx, a.Server)
	if err != nil {
		return h.fail(ctx, ToolListTools, a.Server, err)
	}
	info = h.withFreshPins(ctx, info, a.Server)
	if info.Status != supervisor.StatusUp && info.ToolsKnown {
		// Answered from the snapshot: start the server in the background so
		// that the expected call does not wait for it.
		if err := h.b.Prewarm(ctx, a.Server); err != nil {
			h.log.Debug("prewarm failed", "server", a.Server, "error", err.Error())
		}
	}
	entries := []toolEntry{}
	lockInfo := info // the list just read, not the snapshot taken before it
	lockInfo.Tools = tools
	for _, t := range visibleTools(acc.toolFilter(ctx, info.Config, a.Server), tools) {
		entries = append(entries, toolEntry{
			Name: t.Name, Description: oneLine(t.Description), Annotations: hintsToList(t.Annotations),
			HasOutputSchema: t.OutputSchema != nil, Locked: lockInfo.Locked(t.Name),
			LockedWhen:    lockedWhen(lockInfo, t.Name),
			ChangePending: changePending(info, t.Name),
		})
	}
	return result(map[string]any{"server": a.Server, "tools": entries})
}

// lockedWhen describes the unlock rules that lock some calls of tool, or nil if
// the tool is locked for every call (or has no rule): a bot reads it to know
// which arguments need an unlock. It holds the operator's own conditions, never
// anything of a call.
func lockedWhen(info supervisor.Info, tool string) []string {
	if info.Config.Unlock == nil || info.Locked(tool) {
		return nil
	}
	var out []string
	for i := range info.Config.Unlock.Rules {
		if r := &info.Config.Unlock.Rules[i]; r.AppliesTo(tool) {
			out = append(out, r.Describe())
		}
	}
	return out
}

// withFreshPins returns info with the pinning state as it is after the tools
// were read: a server whose tools were not known before has been woken for
// them, and what pinning holds back is only known now.
func (h *Hub) withFreshPins(ctx context.Context, info supervisor.Info, server string) supervisor.Info {
	if info.Pins == nil {
		return info
	}
	if fresh, _, err := h.serverInfo(ctx, server); err == nil {
		info.Pins = fresh.Pins
	}
	return info
}

// changePending reports whether the server changed tool after its approval.
func changePending(info supervisor.Info, tool string) bool {
	return info.Pins != nil && slices.Contains(info.Pins.Changed, tool)
}

func (h *Hub) findTool(ctx context.Context, server, tool string) (supervisor.Info, *mcp.Tool, error) {
	info, acc, err := h.serverInfo(ctx, server)
	if err != nil {
		return info, nil, err
	}
	f := acc.toolFilter(ctx, info.Config, server)
	if !f.Allowed(tool) {
		return info, nil, unknownTool(server, tool, f, info.Tools)
	}
	tools, err := h.b.Tools(ctx, server)
	if err != nil {
		return info, nil, err
	}
	info.Tools = tools // the list just read: the lock decision looks at its annotations
	info = h.withFreshPins(ctx, info, server)
	for _, t := range tools {
		if t.Name == tool {
			return info, t, nil
		}
	}
	return info, nil, unknownTool(server, tool, f, tools)
}

// unknownTool is the error for a tool the bot cannot call. tools are the
// server's tools as far as known (nil if not); only those the filter lets the
// bot see are ever offered as a suggestion.
//
// The typed name is bot input and the request body allows far more than a tool
// name has (validToolName: 128): the message shows only its first maxTypedLen
// bytes, as it is quoted (up to four times the size for control bytes), sent
// twice (text and structured content) and logged.
func unknownTool(server, tool string, f *toolfilter.Filter, tools []*mcp.Tool) *toolError {
	shown := shorten(tool, maxTypedLen)
	msg := fmt.Sprintf("server %q has no tool %q; call list_tools for its tools", server, shown)
	if len(tools) > 0 {
		if s := suggestTools(tool, visibleTools(f, tools)); len(s) > 0 {
			msg = fmt.Sprintf("server %q has no tool %q; did you mean %s? Call list_tools for its tools", server, shown, strings.Join(quoteAll(s), ", "))
		}
	}
	return &toolError{code: CodeUnknownTool, msg: msg}
}

// shorten cuts s to at most n bytes, not in the middle of a rune, and marks the
// cut with an ellipsis.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func quoteAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = fmt.Sprintf("%q", n)
	}
	return out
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
	// What a tool does not have is left out; "locked": false is a statement.
	out := map[string]any{"server": a.Server, "name": t.Name, "inputSchema": t.InputSchema, "locked": info.Locked(t.Name)}
	if t.Title != "" {
		out["title"] = t.Title
	}
	if t.Description != "" {
		out["description"] = t.Description
	}
	if t.OutputSchema != nil {
		out["outputSchema"] = t.OutputSchema
	}
	if t.Annotations != nil {
		out["annotations"] = t.Annotations
	}
	if changePending(info, t.Name) {
		out["changePending"] = true
	}
	if w := lockedWhen(info, t.Name); len(w) > 0 {
		out["lockedWhen"] = w
	}
	return result(out)
}

// takeCall counts a call of the calling bot against the call limit of tool, if
// the server has one for it. It returns the error for a call that is over the
// limit, and otherwise a function that gives the call back. The counter is per
// bot, server and tool. A request without a bot (which the authentication in
// front of the hub never lets through) is counted like a bot without a name.
func (h *Hub) takeCall(ctx context.Context, cfg *config.Server, server, tool string) (release func(), te *toolError) {
	rate, ok := cfg.RateLimit(tool)
	if !ok {
		return func() {}, nil
	}
	bot, _ := auth.Bot(ctx)
	key := ratelimit.Key{Bot: bot, Server: server, Tool: tool}
	r := h.limits.Take(key, rate.Calls, rate.Window)
	if !r.Allowed {
		secs := max(int((r.RetryAfter+time.Second-1)/time.Second), 1)
		h.log.Info("call refused by the call limit", "bot", bot, "server", server, "tool", tool, "retryAfterSeconds", secs)
		return nil, &toolError{
			code: CodeRateLimited, retryAfter: secs,
			msg: fmt.Sprintf("tool %q of server %q is limited to %d calls per %d minutes and the limit is used up; try again in %d seconds",
				tool, server, rate.Calls, int(rate.Window/time.Minute), secs),
		}
	}
	return sync.OnceFunc(func() { h.limits.Release(key, r) }), nil
}

// argsProblem is the part of an argument error that is safe to show a bot: it
// names the problem, never the content.
func argsProblem(err error) string {
	if errors.Is(err, unlock.ErrAmbiguousArgs) {
		return strings.TrimPrefix(err.Error(), unlock.ErrAmbiguousArgs.Error()+": ")
	}
	return "not valid JSON"
}

func (h *Hub) wakeServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, _, err := h.serverInfo(ctx, a.Server); err != nil {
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
	bot, _ := auth.Bot(ctx)
	info, _ := h.b.InfoFor(bot, a.Server) // existence was checked above
	return result(statusResult(a.Server, info))
}

func (h *Hub) sleepServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, _, err := h.serverInfo(ctx, a.Server); err != nil {
		return h.fail(ctx, ToolSleepServer, a.Server, err)
	}
	if err := h.b.Sleep(ctx, a.Server); err != nil {
		return h.fail(ctx, ToolSleepServer, a.Server, err)
	}
	bot, _ := auth.Bot(ctx)
	info, _ := h.b.InfoFor(bot, a.Server) // existence was checked above
	return result(statusResult(a.Server, info))
}

// statusResult is the answer of wake_server and sleep_server: the status and,
// for a running stdio server whose memory can be read, its resident memory.
func statusResult(name string, info supervisor.Info) map[string]any {
	out := map[string]any{"server": name, "status": string(info.Status)}
	if info.MemoryBytes != nil {
		out["memoryBytes"] = *info.MemoryBytes
	}
	if info.CPUPercent != nil {
		out["cpuPercent"] = *info.CPUPercent
	}
	return out
}

func (h *Hub) requestUnlock(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	info, acc, err := h.serverInfo(ctx, a.Server)
	if err != nil {
		return h.fail(ctx, ToolRequestUnlock, a.Server, err)
	}
	if info.Config.Unlock == nil {
		return errorResult(errorf(CodeInvalidArguments, "server %q is not locked; call its tools directly", a.Server)), nil
	}
	if a.Minutes != nil && (*a.Minutes < 0 || *a.Minutes > config.MaxUnlockMinutes) {
		return errorResult(errorf(CodeInvalidArguments, "\"minutes\" must be between 0 and %d", config.MaxUnlockMinutes)), nil
	}
	tools, te := askedTools(a, info.Config.Unlock.ToolLimit())
	if te != nil {
		return errorResult(te), nil
	}
	// A tool that is hidden from the bot does not exist for it: the answer is
	// the one for an unknown tool, whether the tool is locked or not.
	filter := acc.toolFilter(ctx, info.Config, a.Server)
	// A pattern is no tool: the unlock service says so.
	pattern := strings.Contains(a.Tool, "*")
	for _, tool := range tools {
		if !pattern && !filter.Allowed(tool) {
			return errorResult(unknownTool(a.Server, tool, filter, info.Tools)), nil
		}
	}
	bot, ok := auth.Bot(ctx)
	if !ok || h.opts.Unlocker == nil {
		return errorResult(errorf(CodeLocked, "unlocking is not available on this MCPortal; ask the operator")), nil
	}
	// Nobody is asked about a tool that call_tool would call unknown.
	for _, tool := range tools {
		if pattern {
			break
		}
		if res := h.settleTool(ctx, ToolRequestUnlock, a.Server, tool, &info, filter); res != nil {
			return res, nil
		}
	}
	st, err := h.opts.Unlocker.RequestUnlock(ctx, unlock.Ask{Bot: bot, Server: a.Server, Tool: a.Tool, Tools: a.Tools, Minutes: a.Minutes, Reason: a.Reason})
	if err != nil {
		return errorResult(h.unlockError(ctx, ToolRequestUnlock, a.Server, err)), nil
	}
	if st.Granted {
		out := map[string]any{"server": a.Server, "status": "granted", "unlockedUntil": st.UnlockedUntil.UTC()}
		until := st.UnlockedUntil.UTC().Format(time.RFC3339)
		if len(tools) == 1 {
			out["tool"] = tools[0]
			out["message"] = fmt.Sprintf("tool %q of server %q is unlocked for you until %s; call it", tools[0], a.Server, until)
		} else {
			out["tools"] = tools
			out["message"] = fmt.Sprintf("%s of server %q are unlocked for you until %s; call them", quoteTools(tools), a.Server, until)
		}
		return result(out)
	}
	info2 := h.newUnlockInfo(ctx, st.Request, st.ApprovalError)
	var msg string
	switch {
	case blindSingleCall(st.Request):
		msg = blindCallMessage(st.Request)
	case st.Request.Minutes == 0:
		msg = fmt.Sprintf("an unlock request for a single call of %q is already pending (code %s); wait until it is decided or expires at %s",
			st.Request.Tool, st.Request.Code, st.Request.ExpiresAt.UTC().Format(time.RFC3339))
	case st.Other:
		msg = fmt.Sprintf("an unlock request for %s is already pending (code %s), so %s cannot be requested before it is decided or expires at %s",
			quoteTools(st.Request.AllTools()), st.Request.Code, quoteNames(tools), st.Request.ExpiresAt.UTC().Format(time.RFC3339))
	default:
		again := "the tool"
		if len(tools) > 1 {
			again = "the tools"
		}
		msg = fmt.Sprintf("unlock request for %s pending: tell the operator the code %s and wait for the approval, then call "+again+" again; the request expires at %s",
			quoteTools(tools), st.Request.Code, st.Request.ExpiresAt.UTC().Format(time.RFC3339))
	}
	if st.Capped {
		msg += fmt.Sprintf("; the duration was capped to %d minutes", st.Request.Minutes)
	}
	return result(map[string]any{"server": a.Server, "status": "pending", "unlock": info2, "message": msg})
}

// askedTools returns the tools that request_unlock is asked for: the one of
// "tool" or those of "tools", of which it takes at most limit. "tool" can still
// be a pattern, which the unlock service refuses.
func askedTools(a args, limit int) ([]string, *toolError) {
	if a.Tools == nil {
		if a.Tool == "" || !validToolName(a.Tool) {
			return nil, errorf(CodeInvalidArguments, "\"tool\" or \"tools\" is required: a time window covers the tools it names; give a tool name from list_tools")
		}
		return []string{a.Tool}, nil
	}
	if a.Tool != "" {
		return nil, errorf(CodeInvalidArguments, "give \"tool\" or \"tools\", not both")
	}
	if err := unlock.CheckToolList(a.Tools, limit); err != nil {
		return nil, errorf(CodeInvalidArguments, "%s", strings.TrimPrefix(err.Error(), unlock.ErrNotAllowed.Error()+": "))
	}
	for _, tool := range a.Tools {
		if !validToolName(tool) {
			return nil, errorf(CodeInvalidArguments, "\"tools\" holds %q, which is no tool name; give tool names from list_tools", tool)
		}
	}
	return a.Tools, nil
}

// quoteNames writes tool names for a message: "a", "b".
func quoteNames(tools []string) string {
	quoted := make([]string, len(tools))
	for i, tool := range tools {
		quoted[i] = strconv.Quote(tool)
	}
	return strings.Join(quoted, ", ")
}

// quoteTools is quoteNames with the word in front: tool "a", or tools "a", "b".
func quoteTools(tools []string) string {
	if len(tools) == 1 {
		return "tool " + quoteNames(tools)
	}
	return "tools " + quoteNames(tools)
}

func (h *Hub) lockServer(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a, te := parseArgs(req, true, false)
	if te != nil {
		return errorResult(te), nil
	}
	if _, _, err := h.serverInfo(ctx, a.Server); err != nil {
		return h.fail(ctx, ToolLockServer, a.Server, err)
	}
	n := 0
	if bot, ok := auth.Bot(ctx); ok && h.opts.Unlocker != nil {
		var err error
		if n, err = h.opts.Unlocker.Lock(ctx, bot, a.Server); err != nil {
			h.log.Error("ending grants failed", "server", a.Server, "error", err.Error())
			return errorResult(errorf(CodeUpstreamError, "your unlocks of server %q could not be ended; try again", a.Server)), nil
		}
	}
	return result(map[string]any{"server": a.Server, "status": "locked", "endedGrants": n})
}

// gate checks a call to a locked tool. A nil error lets the call pass; via
// says how. With use it also uses up a single-call grant; without it the
// grant stays for the caller to use later.
func (h *Hub) gate(ctx context.Context, a args, use bool) (unlock.Admission, *toolError) {
	bot, ok := auth.Bot(ctx)
	if !ok || h.opts.Unlocker == nil {
		return 0, errorf(CodeLocked, "tool %q of server %q is locked and unlocking is not available on this MCPortal; ask the operator", shorten(a.Tool, maxTypedLen), a.Server)
	}
	admit := h.opts.Unlocker.Check
	if use {
		admit = h.opts.Unlocker.Admit
	}
	via, err := admit(ctx, unlock.Call{Bot: bot, Server: a.Server, Tool: a.Tool, Args: a.Arguments})
	if err != nil {
		return 0, h.unlockError(ctx, ToolCallTool, a.Server, err)
	}
	return via, nil
}

// unlockError maps errors of the unlock service.
func (h *Hub) unlockError(ctx context.Context, tool, server string, err error) *toolError {
	if le, ok := errors.AsType[*unlock.LockedError](err); ok {
		r := le.Request
		var msg string
		switch {
		case le.Other && r.Minutes > 0:
			msg = fmt.Sprintf("server %q is locked; your unlock request for %s is pending (code %s): tell the operator the code, wait for the approval and call again; it expires at %s",
				server, quoteTools(r.AllTools()), r.Code, r.ExpiresAt.UTC().Format(time.RFC3339))
		case le.Other:
			msg = fmt.Sprintf("server %q is locked; your unlock request for a single call of %q is pending (code %s), so this call cannot be requested before it is decided or expires at %s",
				server, r.Tool, r.Code, r.ExpiresAt.UTC().Format(time.RFC3339))
		case blindSingleCall(r):
			msg = blindCallMessage(r)
		default:
			msg = fmt.Sprintf("this call is locked; an unlock request for exactly this call is pending: tell the operator the code %s, wait for the approval and repeat the same call (same arguments); it expires at %s",
				r.Code, r.ExpiresAt.UTC().Format(time.RFC3339))
		}
		te := errorf(CodeLocked, "%s", msg)
		te.unlock = h.newUnlockInfo(ctx, r, le.ApprovalError)
		return te
	}
	if de, ok := errors.AsType[*unlock.DeniedError](err); ok {
		return errorf(CodeDenied, "the operator denied the unlock request for this call at %s; calling again creates a new request", de.At.UTC().Format(time.RFC3339))
	}
	if ce, ok := errors.AsType[*unlock.CooldownError](err); ok {
		return errorf(CodeDenyCooldown, "the operator denied unlocking server %q; do not ask again before %s", server, ce.Until.UTC().Format(time.RFC3339))
	}
	if errors.Is(err, unlock.ErrNotAllowed) {
		return errorf(CodeInvalidArguments, "%s", strings.TrimPrefix(err.Error(), unlock.ErrNotAllowed.Error()+": "))
	}
	if ctx.Err() != nil {
		return errorf(CodeTimeout, "the request was cancelled")
	}
	h.log.Error("unlock check failed", "tool", tool, "server", server, "error", err.Error())
	return errorf(CodeLocked, "the unlock state of server %q could not be checked, so the call stays locked; try again", server)
}

// blindSingleCall reports whether r is a single-call request whose arguments
// cannot be shown to whoever approves (too large): nobody is asked to approve
// it, and it is not submitted later, so waiting for it is pointless.
func blindSingleCall(r store.UnlockRequest) bool {
	return r.Minutes == 0 && !unlock.ShownToApprover(r)
}

// blindCallMessage tells the bot what to do instead of waiting: this call can
// only be unlocked as a time window.
func blindCallMessage(r store.UnlockRequest) string {
	return fmt.Sprintf("this call is locked and its arguments (%d bytes) cannot be shown to the operator in full, so it cannot be approved as a single call and nobody is asked to approve it: do not wait for an approval. It can only be unlocked as a time window for the tool %q: tell the operator the code %s and ask for a time window; "+
		"you can also call request_unlock with minutes once this request is decided or has expired at %s, or call again with smaller arguments then",
		r.ArgsSize, r.Tool, r.Code, r.ExpiresAt.UTC().Format(time.RFC3339))
}

// unlockInfo is the structured detail of a pending unlock request.
type unlockInfo struct {
	RequestID     string    `json:"requestId"`
	Code          string    `json:"code"`
	Tool          string    `json:"tool,omitempty"`
	Tools         []string  `json:"tools,omitempty"` // instead of tool, for a request that names several
	Minutes       int       `json:"minutes"`
	ExpiresAt     time.Time `json:"expiresAt"`
	ApprovalURL   string    `json:"approvalUrl,omitempty"`
	ApprovalError string    `json:"approvalError,omitempty"`
	// UnlockURL is the request on the password page. The link alone
	// unlocks nothing; it leads to the login.
	UnlockURL string `json:"unlockUrl,omitempty"`
}

func (h *Hub) newUnlockInfo(ctx context.Context, r store.UnlockRequest, approvalErr string) *unlockInfo {
	info := &unlockInfo{
		RequestID: r.ID, Code: r.Code, Tool: r.Tool, Tools: r.Tools, Minutes: r.Minutes, ExpiresAt: r.ExpiresAt.UTC(),
		ApprovalURL: r.ApprovalURL, ApprovalError: approvalErr,
	}
	if h.opts.UnlockPage != nil {
		info.UnlockURL = h.opts.UnlockPage(ctx, r.ID)
	}
	return info
}

// validToolName accepts what approk's unlock action accepts for "tool".
func validToolName(s string) bool {
	if len(s) > maxTypedLen {
		return false
	}
	for _, r := range s {
		alnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alnum && !strings.ContainsRune("_.*-", r) {
			return false
		}
	}
	return true
}
