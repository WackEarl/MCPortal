package hub

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/files"
	"github.com/WackEarl/mcportal/internal/redact"
	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/toolfilter"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// callCtx is what the stages of one call_tool share and leave behind. The
// stages write to it in the order of serveCall; a later stage reads what an
// earlier one found, and the labels of the call event are taken from it, so
// that nothing is looked up or parsed a second time.
type callCtx struct {
	req *mcp.CallToolRequest
	a   args

	// found: the server exists, and info is its state. denied: it exists but
	// is not on the bot's list. Both are only for the labels of the event.
	found, denied bool
	info          supervisor.Info
	access        *accessState // the access lists that go with info

	filter           *toolfilter.Filter // set by the filter stage
	argMode, resMode config.ScanMode
	reportWarned     func()     // reports a warned secret when the call is about to be sent; nil if none
	release          func()     // gives the counted call back; set by the limit stage, never nil
	neverRepeat      bool       // an operator approved exactly this call
	window           bool       // the gate passed the call on a time window and wrote it to the audit log
	useGrant         bool       // the call was passed on a single-call grant that is not used up yet
	granted          bool       // the single-call grant was used up: the call is being sent
	refused          *toolError // set when the call was no longer allowed by the time it was to be sent
	called           bool       // the call was handed to the server (it may have been woken)
	sent             bool       // the call was sent at least once

	redactor *redact.Redactor // set by stageCall when the call is back; nil: nothing is redacted

	// Set by the files stage.
	links   bool            // the bot wants links instead of binary data
	spans   []fileSpan      // where the arguments name files
	files   []*files.Handle // these files, each once, open
	cleanup []func()        // run when the call has ended, however it ends
}

// end closes the files of the call and gives its slot back.
func (c *callCtx) end() {
	for _, f := range slices.Backward(c.cleanup) {
		f()
	}
}

// newCallCtx starts a call. release does nothing until the limit stage has
// counted the call, so that a gate that runs without it (the stages in another
// order) refuses the call instead of panicking.
func newCallCtx(req *mcp.CallToolRequest) *callCtx {
	return &callCtx{req: req, release: func() {}}
}

// callStage is one step of call_tool. It returns nil to let the call go on and
// the answer for the bot to stop it.
type callStage func(ctx context.Context, c *callCtx) *mcp.CallToolResult

// callTool answers call_tool and reports the finished call.
func (h *Hub) callTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	c := newCallCtx(req)
	if h.opts.OnCall == nil {
		return h.serveCall(ctx, c), nil
	}
	start := time.Now()
	res := h.serveCall(ctx, c)
	h.opts.OnCall(h.callEvent(ctx, c, res, time.Since(start)))
	return res, nil
}

// forwardCall is callTool without the event.
func (h *Hub) forwardCall(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return h.serveCall(ctx, newCallCtx(req)), nil
}

// serveCall runs the stages of call_tool in the order of SPEC 5.3: the request
// itself, the bot's server list and the server, the filter (unknown?), the tool
// list, the canonical arguments, the files they name (and the slot for a call
// with files), the schema check, the secret scan of the arguments and of these
// files, the call limit, the unlock gate (the tool's lock and the unlock
// rules for its arguments), then the wake, the check that all this still holds
// (recheck) and the call, then the omission of binary data that the result
// repeats, then the redaction of the listed fields, then the scan of the result,
// then the links in the place of binary data.
// Authentication happens before the request reaches the hub.
//
// This list is the one place that fixes the order, and TestCallToolStageOrder
// pins it: the filter acts before any wake, the schema check and the secret
// scan before the limit and the gate (a call that is refused for them uses no
// call of the limit and no approval), the limit before the gate (a call over
// the limit uses no approval), the gate before every wake or forward. Of the
// steps for the result, the omission compares it as the server sent it, and the
// links come last, so that no file has what the redaction took out. A stage
// that cannot decide refuses the call (fail closed).
func (h *Hub) serveCall(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	defer c.end()
	for _, stage := range []callStage{
		h.stageRequest,
		h.stageServer,
		h.stageFilter,
		h.stageToolList,
		h.stageCanonicalArguments,
		h.stageFiles,
		h.stageSchema,
		h.stageSecretScan,
		h.stageCallLimit,
		h.stageGate,
	} {
		if res := stage(ctx, c); res != nil {
			return res
		}
	}
	res := omitRepeatedBinary(h.stageCall(ctx, c))
	res = h.stageRedact(ctx, c, res)
	res = h.stageResultScan(ctx, c, res)
	return h.linkFiles(ctx, c, res)
}

// stageRequest reads server, tool and arguments of the request.
func (h *Hub) stageRequest(_ context.Context, c *callCtx) *mcp.CallToolResult {
	a, te := parseArgs(c.req, true, true)
	if te != nil {
		return errorResult(te)
	}
	c.a = a
	return nil
}

// stageServer applies the bot's server list and looks the server up. A server
// that is not on the list is reported like one that does not exist.
func (h *Hub) stageServer(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	r, err := h.resolveServer(ctx, c.a.Server)
	c.access, c.found, c.denied = r.access, r.found, r.found && !r.listed
	if r.found {
		c.info = r.info
	}
	if err != nil {
		return h.failResult(ctx, ToolCallTool, c.a.Server, err)
	}
	return nil
}

// stageFilter hides what the filter hides: it comes before any wake, because
// filtered tools do not exist for bots.
func (h *Hub) stageFilter(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	c.filter = c.access.toolFilter(ctx, c.info.Config, c.a.Server)
	if !c.filter.Allowed(c.a.Tool) {
		return errorResult(unknownTool(c.a.Server, c.a.Tool, c.filter, c.info.Tools))
	}
	return nil
}

// stageToolList settles whether the tool exists. With tool pinning the list
// must be one somebody has seen: a call must not pass on a list nobody has
// seen, because the tool may be one the operator has not approved. A name that
// validToolName refuses is looked up in the list too: a made-up one must not
// reach an unlock request or the audit log.
func (h *Hub) stageToolList(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	info := &c.info
	if !info.ToolsKnown && len(c.a.Tool) > maxTypedLen {
		// Nothing says whether the tool exists, but no tool has a name of
		// this length (validToolName, request_unlock refuses it too). A name
		// of up to 1 MB must not reach a limit counter, a secret finding, the
		// gate or an unlock request (which stores it); the answer is the one
		// for an unknown tool. This comes before the list of a pinned server
		// is read, so it wakes nothing.
		return errorResult(unknownTool(c.a.Server, c.a.Tool, c.filter, info.Tools))
	}
	return h.settleTool(ctx, ToolCallTool, c.a.Server, c.a.Tool, info, c.filter)
}

// settleTool answers for a tool that does not exist on the server: the part of
// stageToolList that request_unlock shares with call_tool. It returns nil for a
// tool that is on the list and when nothing says whether it exists (a server
// without tool pinning whose list is not known, asked for a name that
// validToolName accepts). meta is the meta tool that asks. A list that is read
// here goes into info.
func (h *Hub) settleTool(ctx context.Context, meta, server, tool string, info *supervisor.Info, filter *toolfilter.Filter) *mcp.CallToolResult {
	if info.Pins != nil && info.Pins.Unreadable {
		return h.failResult(ctx, meta, server, supervisor.ErrPinsUnreadable)
	}
	if !info.ToolsKnown && (info.Pins != nil || !validToolName(tool)) {
		// Read the list (this wakes the server, like list_tools does) and
		// decide on what it says.
		tools, err := h.b.Tools(ctx, server)
		if err != nil {
			return h.failResult(ctx, meta, server, err)
		}
		info.Tools, info.ToolsKnown = tools, true
	}
	if info.ToolsKnown && !hasTool(info.Tools, tool) {
		return errorResult(unknownTool(server, tool, filter, info.Tools))
	}
	return nil
}

// stageCanonicalArguments makes what the operator sees, what is hashed and what
// the server receives the same bytes: the canonical form. Arguments that
// parsers read differently (repeated keys, invalid UTF-8) are refused.
func (h *Hub) stageCanonicalArguments(_ context.Context, c *callCtx) *mcp.CallToolResult {
	if hasArguments(c.a.Arguments) {
		canon, err := unlock.Canonical(c.a.Arguments)
		if err != nil {
			return errorResult(errorf(CodeInvalidArguments, "the arguments of the call are refused: %s", argsProblem(err)))
		}
		c.a.Arguments = canon
	}
	return nil
}

// stageSchema checks the arguments against the tool's input schema. It runs
// after the filter (the tool exists for this bot, so the answer reveals nothing
// hidden) and before the unlock gate, so a call that cannot work never uses up
// a single-call approval. A tool whose schema cannot be used is let through.
func (h *Hub) stageSchema(_ context.Context, c *callCtx) *mcp.CallToolResult {
	if !c.info.ToolsKnown {
		return nil
	}
	if t := toolNamed(c.info.Tools, c.a.Tool); t != nil {
		if te := h.validateArguments(c.a.Server, t, c.a.Arguments); te != nil {
			return errorResult(te)
		}
	}
	return nil
}

// stageSecretScan looks for a secret in the arguments: after the schema check
// (the arguments are well-formed and the tool exists for the bot), before the
// call limit and the unlock gate, so that a call that is refused for it uses
// neither a call of the limit nor an approval, and never lands in an unlock
// request. A server that only warns reports it when the call is about to be
// sent (stageCall), after the grant is used up: a call that is not sent is not
// reported.
func (h *Hub) stageSecretScan(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	c.argMode, c.resMode = c.info.Config.ScanModes()
	if c.argMode == config.ScanOff {
		return nil
	}
	inFiles, err := c.scanFiles()
	if err != nil {
		return errorResult(h.fileReadError(c, err))
	}
	report, te := h.scanArguments(ctx, c.info, c.a, c.argMode, inFiles)
	if te != nil {
		return errorResult(te)
	}
	c.reportWarned = report
	return nil
}

// stageCallLimit counts the call against the call limit of the tool. It comes
// after the filter and the schema check (a call that cannot work or a tool the
// bot may not see uses no call) and before the unlock gate (a call that is over
// the limit uses up no approval). The call is counted from here on; the gate
// gives it back if it refuses the call, because then it does not run.
func (h *Hub) stageCallLimit(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	release, te := h.takeCall(ctx, c.info.Config, c.a.Server, c.a.Tool)
	if te != nil {
		return errorResult(te)
	}
	c.release = release
	return nil
}

// stageGate holds a call to a locked tool before every forward (fail closed:
// with lockUnlessReadOnly a tool whose annotations are not known is locked).
// It also holds a call that an unlock rule of the server locks for its
// arguments. They are the canonical ones, the bytes that the server receives. A
// rule that cannot decide locks.
func (h *Hub) stageGate(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	locked, rule := c.info.LockedFor(c.a.Tool, c.a.Arguments)
	if !locked {
		return nil
	}
	via, te := h.passLock(ctx, c, rule)
	if te != nil {
		c.release()
		return errorResult(te)
	}
	// The operator approved this one call: it is never sent twice. The grant
	// is only checked here; stageCall uses it up when the call is sent.
	c.neverRepeat = via == unlock.ViaSingleCall
	c.useGrant = c.neverRepeat
	c.window = via == unlock.ViaWindow
	return nil
}

// passLock asks the gate about a call that is locked, by the unlock rule with
// the number rule if that is not 0. A single-call grant is not used up.
func (h *Hub) passLock(ctx context.Context, c *callCtx, rule int) (unlock.Admission, *toolError) {
	via, te := h.gate(ctx, c.a, false)
	if te != nil && rule != 0 {
		h.log.Info("call locked by an unlock rule", "server", c.a.Server, "tool", shorten(c.a.Tool, maxTypedLen), "rule", rule)
		if te.code == CodeLocked {
			te.msg += "; it is locked because of its arguments (see lockedWhen in list_tools), other arguments need no unlock"
		}
	}
	return via, te
}

// recheck decides right before a call is sent, also before it is repeated after
// a broken connection (c.sent), whether it is still allowed. The
// start of a sleeping server can take minutes; in that time a time window can
// end or be taken back, and a reload can lock or hide the tool or take the
// server away from the bot. So the server, its filter and its lock are looked
// up again, in the order of the stages, and the call is sent only on a clear
// yes. What a call costs is paid here too: a single-call grant is used up.
func (h *Hub) recheck(ctx context.Context, c *callCtx) *toolError {
	r, err := h.resolveServer(ctx, c.a.Server)
	if err != nil {
		c.found, c.denied = r.found, r.found && !r.listed
		return h.failError(ctx, ToolCallTool, c.a.Server, err)
	}
	info := r.info
	if f := r.access.toolFilter(ctx, info.Config, c.a.Server); !f.Allowed(c.a.Tool) {
		c.filter = f
		return unknownTool(c.a.Server, c.a.Tool, f, info.Tools)
	}
	if c.useGrant {
		// Also if the tool is open by now: the operator approved one call.
		if _, te := h.gate(ctx, c.a, true); te != nil {
			return te
		}
		c.granted = true
		return nil
	}
	locked, rule := info.LockedFor(c.a.Tool, c.a.Arguments)
	if !locked {
		return nil
	}
	if c.window {
		// The gate has written the use of the window to the audit log; this
		// only looks whether it still holds.
		bot, _ := auth.Bot(ctx)
		_, ok, err := h.opts.Unlocker.UnlockedUntil(ctx, bot, c.a.Server, c.a.Tool)
		if err != nil {
			return h.unlockError(ctx, ToolCallTool, c.a.Server, err)
		}
		if ok {
			return nil
		}
	}
	if c.sent {
		// Locked since the first attempt. Asking the gate would create an unlock
		// request that the bot is not told about: it learns only that the call
		// was interrupted, and asks if it calls again.
		return errorf(CodeLocked, "tool %q of server %q is locked now", c.a.Tool, c.a.Server)
	}
	via, te := h.passLock(ctx, c, rule)
	if te != nil {
		return te
	}
	if via != unlock.ViaWindow {
		// A single-call grant that the gate did not see. This call is not
		// marked as never to be repeated (WithoutRetry), so it must not use the
		// grant; the next one passes the gate on it.
		return errorf(CodeLocked, "tool %q of server %q was locked while the server started, so the call was not sent; the operator's approval for this call was not used up, so repeat the same call (same arguments)", c.a.Tool, c.a.Server)
	}
	c.window = true
	return nil
}

// stageCall wakes the server if needed and sends the call. What comes back is
// the upstream result, or the mapped error.
func (h *Hub) stageCall(ctx context.Context, c *callCtx) *mcp.CallToolResult {
	if c.neverRepeat {
		ctx = supervisor.WithoutRetry(ctx)
	}
	// Whether the call may go out, and what it costs, is settled only when it is
	// about to be sent, after the server has started. If the server does not
	// start or the bot gives up, nothing was sent: the approval stays and no
	// secret is reported. The gate and this step are separate, so a parallel call
	// may have used a single-call approval in between, or it ran out or was
	// revoked; this call is then locked again and asks anew, and so is any answer
	// that is not a clear yes (a failing database, a bot that gave up).
	ctx = supervisor.WithBeforeSend(ctx, func(ctx context.Context) error {
		if c.sent {
			return h.recheckRepeat(ctx, c)
		}
		if te := h.recheck(ctx, c); te != nil {
			c.refused = te
			return te
		}
		if c.reportWarned != nil {
			c.reportWarned()
		}
		if len(c.files) > 0 {
			refs := make([]fileref.Ref, len(c.files))
			for i, f := range c.files {
				refs[i] = f.Ref
			}
			h.reportFiles(ctx, c, files.EventSent, refs)
		}
		c.sent = true
		return nil
	})
	var callArgs any
	if hasArguments(c.a.Arguments) {
		// The content of the files goes only to the server: c.a keeps the
		// references for the checks before the call is sent.
		full, err := c.withFiles()
		if err != nil {
			c.release()
			return errorResult(h.fileReadError(c, err))
		}
		callArgs = full
	}
	if c.info.Pins != nil {
		// The decisions above were made on this definition of the tool. The
		// server may be woken for the call and bring another one (it changed
		// while it slept): the call is only sent if the session serves the
		// same definition.
		if t := toolNamed(c.info.Tools, c.a.Tool); t != nil {
			ctx = supervisor.WithServedTool(ctx, t)
		}
	}
	c.called = true
	sendCtx, cancel := untilBotLeaves(ctx, c)
	res, err := h.b.Call(sendCtx, c.a.Server, c.a.Tool, callArgs)
	cancel()
	if err == nil {
		h.reportFetched(ctx, c, res)
	}
	c.redactor = h.redactorOf(ctx, c)
	if c.refused != nil {
		c.release()
		return errorResult(c.refused)
	}
	if err != nil {
		err = h.redactError(ctx, c.a.Server, c.a.Tool, c.redactor, err)
		te := h.failError(ctx, ToolCallTool, c.a.Server, err)
		if c.useGrant && !c.granted {
			te = h.approvalKept(c, te)
		}
		res = errorResult(te)
	}
	return res
}

// fileReadError is the answer for a file that cannot be read any more.
func (h *Hub) fileReadError(c *callCtx, err error) *toolError {
	h.log.Error("reading an uploaded file failed", "server", c.a.Server, "error", err.Error())
	return errorf(CodeFileError, "an uploaded file could not be read, so the call was not sent; upload it again")
}

// recheckRepeat is recheck before a call is sent again. A call that is no longer
// allowed is not repeated, but its first attempt may have run: it stays a call
// that was sent (it counts for the call limit and in the metrics as interrupted),
// so nothing is written to c. The error becomes part of ErrCallInterrupted: its
// text is for the log, and it is no toolError, so the bot does not get the
// reason.
func (h *Hub) recheckRepeat(ctx context.Context, c *callCtx) error {
	repeat := *c
	if te := h.recheck(ctx, &repeat); te != nil {
		return errors.New("not repeated: " + te.Error())
	}
	return nil
}

// approvalKept says in the answer and in the log that a call that failed before
// it was sent has not used up its approval: the bot repeats the call, and the
// operator reading the log knows that the approval was not wasted.
func (h *Hub) approvalKept(c *callCtx, te *toolError) *toolError {
	h.log.Info("single-call approval kept", "server", shorten(c.a.Server, maxTypedLen), "tool", shorten(c.a.Tool, maxTypedLen), "code", string(te.code))
	kept := *te
	kept.msg += "; the operator's approval for this call was not used up and stays valid until it expires, so repeat the same call (same arguments) instead of asking again"
	return &kept
}

// stageResultScan scans what came back, the mapped error too: it carries part of
// what the server said.
func (h *Hub) stageResultScan(ctx context.Context, c *callCtx, res *mcp.CallToolResult) *mcp.CallToolResult {
	if c.resMode == config.ScanOff {
		return res
	}
	return h.guardResult(ctx, c.info, c.a, res, c.resMode)
}

// hasArguments reports whether the arguments of a call carry anything to send.
func hasArguments(raw []byte) bool { return len(raw) > 0 && string(raw) != "null" }

// toolNamed is the entry of tools called name, or nil.
func toolNamed(tools []*mcp.Tool, name string) *mcp.Tool {
	for _, t := range tools {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// callEvent labels a finished call_tool from what its stages found. Server and
// tool are only taken over if they exist: what a bot sends must never become a
// label value.
func (h *Hub) callEvent(ctx context.Context, c *callCtx, res *mcp.CallToolResult, d time.Duration) CallEvent {
	ev := CallEvent{Server: LabelUnknown, Tool: LabelUnknown, Outcome: OutcomeOK, Duration: d}
	if res != nil && res.IsError {
		if p, ok := res.StructuredContent.(errorPayload); ok {
			ev.Outcome = string(p.Code)
		} else {
			ev.Outcome = OutcomeToolError
		}
	}
	if !c.found {
		return ev
	}
	ev.Server = c.info.Name
	if c.denied {
		ev.Outcome = OutcomeDenied
		return ev
	}
	info := c.info
	if c.called {
		// The call may have woken the server and with it brought its tools.
		bot, _ := auth.Bot(ctx)
		if fresh, err := h.b.LookupFor(bot, c.a.Server); err == nil {
			info = fresh
		}
	}
	f := c.filter
	if f == nil {
		f = c.access.toolFilter(ctx, info.Config, c.a.Server)
	}
	if hasTool(info.Tools, c.a.Tool) && f.Allowed(c.a.Tool) {
		ev.Tool = c.a.Tool
	}
	return ev
}
