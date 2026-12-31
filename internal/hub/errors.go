package hub

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/supervisor"
	"github.com/WackEarl/mcportal/internal/upstream"
)

// Code is the machine-readable error code of a failed meta-tool call.
type Code string

// Error codes. They are part of the public behaviour.
const (
	CodeUnknownServer    Code = "unknown_server"
	CodeUnknownTool      Code = "unknown_tool"
	CodeServerDown       Code = "server_down"
	CodeWakeTimeout      Code = "wake_timeout"
	CodeWakeConflict     Code = "wake_conflict"
	CodeLocked           Code = "locked"
	CodeDenyCooldown     Code = "deny_cooldown"
	CodeDenied           Code = "denied"
	CodeInvalidArguments Code = "invalid_arguments"
	CodeUpstreamError    Code = "upstream_error"
	CodeTimeout          Code = "timeout"
	CodeConfigError      Code = "config_error"
	// CodeRateLimited is a call refused because the call limit of the tool is
	// used up.
	CodeRateLimited Code = "rate_limited"
	// CodeToolsChanged is a call that was not sent because the tool list of a
	// server with tool pinning changed while the server was woken for it.
	CodeToolsChanged Code = "tools_changed"
	// CodeSecretDetected is a call that was not sent, or a result that was
	// withheld, because it contains what looks like a secret ("secretScan").
	CodeSecretDetected Code = "secret_detected"
	// CodeFileError is a transfer over a link that is not possible: too many
	// open uploads, or an answer whose files cannot be handed out.
	CodeFileError Code = "file_error"
	// CodeResultWithheld is a result that was withheld because the fields of
	// "redactResults" could not be redacted in it.
	CodeResultWithheld Code = "result_withheld"
)

// toolError is a meta-tool failure with a code and a message for the bot.
// The message names the state and the next step, never hosts, headers,
// environment values or paths.
type toolError struct {
	code   Code
	msg    string
	unlock *unlockInfo // set for locked calls with a pending request
	// retryAfter is set for rate_limited: whole seconds until a call may work.
	retryAfter int
}

func (e *toolError) Error() string { return string(e.code) + ": " + e.msg }

func errorf(code Code, format string, args ...any) *toolError {
	return &toolError{code: code, msg: fmt.Sprintf(format, args...)}
}

// errorPayload is the structured content of an error result.
type errorPayload struct {
	Code    Code        `json:"code"`
	Message string      `json:"message"`
	Unlock  *unlockInfo `json:"unlock,omitempty"`
	// RetryAfterSeconds is set for rate_limited.
	RetryAfterSeconds int `json:"retryAfterSeconds,omitempty"`
}

func errorResult(e *toolError) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: e.Error()}},
		StructuredContent: errorPayload{Code: e.code, Message: e.msg, Unlock: e.unlock, RetryAfterSeconds: e.retryAfter},
	}
}

// mapError turns an internal error into a tool error for server. Internal
// texts are not passed through.
func mapError(ctx context.Context, server string, err error) *toolError {
	if te, ok := errors.AsType[*toolError](err); ok {
		return te
	}
	switch {
	case errors.Is(err, supervisor.ErrUnknownServer):
		return errorf(CodeUnknownServer, "unknown server %q; call list_servers for the available servers", shorten(server, maxTypedLen))
	case errors.Is(err, supervisor.ErrPinsUnreadable):
		return errorf(CodeConfigError, "the approved tools of server %q cannot be read, so none of its tools is served; tell the operator", server)
	case errors.Is(err, supervisor.ErrTooManyInstances):
		return errorf(CodeConfigError, "server %q has too many instances for bots and none is free for this one; tell the operator", server)
	case errors.Is(err, supervisor.ErrConfig):
		return errorf(CodeConfigError, "server %q has a config error and is not served; the operator has to fix the configuration", server)
	case errors.Is(err, supervisor.ErrWakeConflict):
		return errorf(CodeWakeConflict, "server %q was not started because another container that must not run at the same time is running; try again later", server)
	case errors.Is(err, supervisor.ErrWakeTimeout):
		return errorf(CodeWakeTimeout, "server %q did not start in time; try again in a minute", server)
	case errors.Is(err, supervisor.ErrToolsChanged) && !errors.Is(err, supervisor.ErrCallInterrupted):
		return errorf(CodeToolsChanged, "the tools of server %q changed while it started, so the call was not sent; call it again and it is checked against the new list", server)
	case errors.Is(err, supervisor.ErrCallInterrupted) && errors.Is(err, upstream.ErrResultTooLarge):
		var limit int64
		if tl, ok := errors.AsType[*upstream.ResultTooLargeError](err); ok {
			limit = tl.Limit
		}
		return errorf(CodeUpstreamError, "server %q sent an answer that is larger than MCPortal accepts (%d MiB), so the connection was closed; the call may have run; ask for less data", server, limit>>20)
	case errors.Is(err, supervisor.ErrCallInterrupted):
		return errorf(CodeUpstreamError, "the connection to server %q failed during the call, so it may or may not have run; check its effect before repeating it (the server reconnects in the background)", server)
	case errors.Is(err, upstream.ErrRequestTooLarge):
		return errorf(CodeUpstreamError, "server %q refused the request because it is too large (HTTP 413), so the tool did not run; the server has a size limit of its own, send less data", server)
	case errors.Is(err, upstream.ErrCallTimeout):
		return errorf(CodeTimeout, "server %q did not answer in time (no result and no progress); the call was cancelled", server)
	case errors.Is(err, upstream.ErrProtocol):
		msg := "the request was rejected"
		if je, ok := errors.AsType[*jsonrpc.Error](err); ok {
			msg = fmt.Sprintf("the request was rejected (code %d: %s)", je.Code, truncate(je.Message, 200))
		}
		return errorf(CodeUpstreamError, "server %q: %s", server, msg)
	case errors.Is(err, supervisor.ErrServerRemoved):
		return errorf(CodeServerDown, "server %q was stopped by a change of the configuration; call list_servers for the available servers, and try again if it is still there", server)
	case errors.Is(err, supervisor.ErrStopped):
		return errorf(CodeServerDown, "MCPortal is shutting down; try again shortly")
	case errors.Is(err, supervisor.ErrServerDown), errors.Is(err, upstream.ErrTransport):
		return errorf(CodeServerDown, "server %q is down; try again later, it reconnects or starts on the next call", server)
	case ctx.Err() != nil:
		return errorf(CodeTimeout, "the request was cancelled")
	}
	return errorf(CodeUpstreamError, "server %q failed; try again later", server)
}

func isAlwaysRunning(err error) bool { return errors.Is(err, supervisor.ErrAlwaysRunning) }
