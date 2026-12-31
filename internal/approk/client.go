// Package approk binds MCPortal to approk (github.com/WackEarl/approk) as an
// ordinary API client: it requests runs of the unlock action, reads them
// back and receives approk's signed callbacks. approk itself needs no
// changes, only the action, an API client and optionally a callback URL.
package approk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// DefaultAction is the ID of the unlock action in approk.
const DefaultAction = "mcportal-unlock"

// Errors.
var (
	// ErrInvalidParams: a value does not fit the parameter patterns of the
	// unlock action, so approk would refuse it.
	ErrInvalidParams error = invalidParams{}
	// ErrUnavailable: approk could not be reached or answered with an error.
	ErrUnavailable = errors.New("approk unavailable")
	// ErrRefused: approk refused the request (4xx).
	ErrRefused = errors.New("approk refused the request")
	// ErrCancelForbidden: the client has no right to cancel runs. Grant it
	// with `approk client add ... --cancel`; MCPortal works without it, but
	// an operator can then approve a request that MCPortal has already ended.
	ErrCancelForbidden = unlock.ErrCancelForbidden
	// ErrCancelUnauthorized: approk rejected the client token (HTTP 401).
	ErrCancelUnauthorized = unlock.ErrCancelUnauthorized
)

// invalidParams is ErrInvalidParams: the same values stay invalid.
type invalidParams struct{}

func (invalidParams) Error() string { return "value not accepted by the approk unlock action" }

func (invalidParams) Is(target error) bool { return target == unlock.ErrRefusedForGood }

// The parameter patterns of the unlock action (see docs/approk.md).
var (
	namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	toolPattern = regexp.MustCompile(`^[A-Za-z0-9_.*-]{0,128}$`)
	// listedToolPattern is one name of the parameter "tools": no pattern and not
	// empty.
	listedToolPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	codePattern       = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{6}$`)
)

// ValidServerName reports whether approk's unlock action accepts a server
// name. Locked servers with other names can only be unlocked through the
// CLI.
func ValidServerName(name string) bool { return namePattern.MatchString(name) }

// argumentsParam is the optional parameter of the unlock action that carries
// the arguments of a single call; its max_len in characters is
// unlock.MaxShownArguments (see docs/approk.md).
const argumentsParam = "arguments"

// requestParam is the optional parameter of the unlock action that carries the
// first characters of MCPortal's request ID, for display only. An action that
// has it shows server, tool and duration by itself, so the reason of the run
// is then only what the bot wrote.
const requestParam = "request"

// toolsParam is the optional parameter of the unlock action that carries the
// names of all tools of a request for more than one.
const toolsParam = "tools"

// maxResponse limits what is read from an approk answer.
const maxResponse = 1 << 20

// Options configure the client.
type Options struct {
	// BaseURL is approk's address, e.g. https://approk.example.com.
	BaseURL string
	// Token is the API token of MCPortal's approk client.
	Token string
	// Action is the unlock action; default "mcportal-unlock".
	Action string
	// HTTPClient defaults to a client with a 15 s timeout that does not
	// follow redirects.
	HTTPClient *http.Client
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
}

// Client is an approk API client. It implements unlock.Approver.
type Client struct {
	base   *url.URL
	token  string
	action string
	http   *http.Client
	log    *slog.Logger
	// noArguments is set when approk answered that the unlock action has no
	// "arguments" parameter: the arguments of a single call then go into the
	// reason, which every action has.
	noArguments   atomic.Bool
	warnArguments sync.Once
	// noRequest is set when approk answered that the action has no "request"
	// parameter: the reason then names the request itself.
	noRequest   atomic.Bool
	warnRequest sync.Once
	// warnTools limits the warning about an action without "tools" to one.
	warnTools sync.Once
}

// New returns a client.
func New(opts Options) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(opts.BaseURL, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("approk URL must be an absolute http(s) URL without credentials, query or fragment")
	}
	if opts.Token == "" {
		return nil, errors.New("approk token is missing")
	}
	if opts.Action == "" {
		opts.Action = DefaultAction
	}
	if !namePattern.MatchString(opts.Action) {
		return nil, errors.New("approk action ID is invalid")
	}
	if opts.HTTPClient == nil {
		// Never follow redirects: the API answers directly, and a redirect
		// must not carry the bearer token or the run parameters elsewhere.
		opts.HTTPClient = &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Client{base: u, token: opts.Token, action: opts.Action, http: opts.HTTPClient, log: opts.Logger}, nil
}

// Action returns the unlock action ID.
func (c *Client) Action() string { return c.action }

type runRequest struct {
	Params      map[string]any `json:"params"`
	Reason      string         `json:"reason"`
	ApprovalTTL string         `json:"approval_ttl,omitempty"`
}

// minApprovalTTL is the shortest approval_ttl approk accepts.
const minApprovalTTL = time.Minute

// approvalTTL is the approval_ttl for a request that stays valid for ttl in
// MCPortal: whole seconds, rounded up, at least approk's minimum, so the
// approval page shows MCPortal's deadline instead of approk's default. ""
// (approk's default) when ttl is unknown.
func approvalTTL(ttl time.Duration) string {
	if ttl <= 0 {
		return ""
	}
	ttl = (ttl + time.Second - 1).Truncate(time.Second)
	return max(ttl, minApprovalTTL).String()
}

type runResponse struct {
	RunID       string `json:"run_id"`
	State       string `json:"state"`
	ApprovalURL string `json:"approval_url"`
}

// Request creates a run of the unlock action (POST
// /api/v1/actions/{action}/runs) with the parameters server, minutes, tool,
// code and bot. For a single call the approver also sees what will run: the
// canonical arguments in the parameter "arguments". When they are too large to
// show there is no run: unlock.ErrArgumentsNotShown. The arguments are display
// only; the grant stays bound to their hash in MCPortal. So is the parameter
// "request", the first characters of the request ID; with it the reason of the
// run is only the quoted reason of the bot.
//
// A request for several tools has their names in the parameter "tools" and an
// empty "tool". An action without that parameter cannot show the list, so there
// is no second attempt and no run: unlock.ErrToolsNotShown.
func (c *Client) Request(ctx context.Context, r unlock.ApprovalRequest) (unlock.RunRef, error) {
	switch {
	case !namePattern.MatchString(r.Server):
		return unlock.RunRef{}, fmt.Errorf("%w: server name", ErrInvalidParams)
	case !namePattern.MatchString(r.Bot):
		return unlock.RunRef{}, fmt.Errorf("%w: bot name", ErrInvalidParams)
	case !toolPattern.MatchString(r.Tool):
		return unlock.RunRef{}, fmt.Errorf("%w: tool name", ErrInvalidParams)
	case len(r.Tools) > 0 && !validToolList(r):
		return unlock.RunRef{}, fmt.Errorf("%w: list of tools", ErrInvalidParams)
	case !codePattern.MatchString(r.Code):
		return unlock.RunRef{}, fmt.Errorf("%w: code", ErrInvalidParams)
	case r.Minutes < 0 || r.Minutes > 240:
		return unlock.RunRef{}, fmt.Errorf("%w: minutes", ErrInvalidParams)
	}
	if _, tooLarge, _ := shownArguments(r); tooLarge {
		// Never ask an approver to decide on a call that they cannot read.
		return unlock.RunRef{}, unlock.ErrArgumentsNotShown
	}
	var out runResponse
	sent := optionalParams{request: !c.noRequest.Load(), arguments: !c.noArguments.Load()}
	err := c.create(ctx, r, sent, &out)
	if known := c.knownParams(sent, err); known != sent && !rejectsParam(err, toolsParam) {
		// An action defined before these parameters existed: ask again with
		// their content in the reason. approk names all unknown parameters in
		// one answer, so once is enough.
		err = c.create(ctx, r, known, &out)
	}
	if len(r.Tools) > 0 && rejectsParam(err, toolsParam) {
		c.warnTools.Do(func() {
			c.log.Warn("the approk unlock action has no \"tools\" parameter, so requests for several tools are not sent to approk. Add the parameter to the action (docs/approk.md)", "action", c.action)
		})
		return unlock.RunRef{}, fmt.Errorf("%w: %w", unlock.ErrToolsNotShown, err)
	}
	if err != nil {
		return unlock.RunRef{}, err
	}
	if out.RunID == "" {
		return unlock.RunRef{}, fmt.Errorf("%w: answer without run_id", ErrUnavailable)
	}
	return unlock.RunRef{ID: out.RunID, ApprovalURL: out.ApprovalURL}, nil
}

// validToolList reports whether the unlock action accepts the list of r: up to
// config.MaxUnlockTools names, and no single tool next to it.
func validToolList(r unlock.ApprovalRequest) bool {
	return r.Tool == "" && r.Minutes > 0 && len(r.Tools) <= config.MaxUnlockTools &&
		!slices.ContainsFunc(r.Tools, func(tool string) bool { return !listedToolPattern.MatchString(tool) })
}

// optionalParams are the parameters that an unlock action may lack without
// harm, because the reason can take their content.
type optionalParams struct{ request, arguments bool }

// knownParams returns the parameters of sent that the action has, going by
// approk's answer err. A missing one is remembered and logged once.
func (c *Client) knownParams(sent optionalParams, err error) optionalParams {
	known := sent
	if sent.request && rejectsParam(err, requestParam) {
		known.request = false
		c.noRequest.Store(true)
		c.warnRequest.Do(func() {
			c.log.Warn("the approk unlock action has no \"request\" parameter; the request is named in the reason instead. Add the parameter to the action (docs/approk.md) and restart MCPortal", "action", c.action)
		})
	}
	if sent.arguments && rejectsParam(err, argumentsParam) {
		known.arguments = false
		c.noArguments.Store(true)
		c.warnArguments.Do(func() {
			c.log.Warn("the approk unlock action has no \"arguments\" parameter; the arguments of a single call are shown in the reason instead. Add the parameter to the action (docs/approk.md) and restart MCPortal", "action", c.action)
		})
	}
	return known
}

// create posts one run request. What with leaves out goes into the reason.
func (c *Client) create(ctx context.Context, r unlock.ApprovalRequest, with optionalParams, out *runResponse) error {
	params := map[string]any{"server": r.Server, "minutes": r.Minutes, "tool": r.Tool, "code": r.Code, "bot": r.Bot}
	if len(r.Tools) > 0 {
		params[toolsParam] = strings.Join(r.Tools, unlock.ToolSeparator)
	}
	short := r.RequestID[:min(len(r.RequestID), 8)]
	var reason []string // joined by "; "
	if with.request {
		params[requestParam] = short
	} else {
		intro := "MCPortal unlock request " + short
		if r.Minutes == 0 {
			intro += ": one call of " + r.Tool + " on " + r.Server
		}
		reason = append(reason, intro)
	}
	if r.Reason != "" {
		quoted := `"` + unlock.QuoteForDisplay(r.Reason) + `"`
		if !with.request {
			quoted = "reason, written by the bot: " + quoted
		}
		reason = append(reason, quoted)
	}
	if text, _, single := shownArguments(r); single {
		if with.arguments {
			params[argumentsParam] = text
		} else {
			reason = append(reason, "arguments: "+text)
		}
	}
	body, err := json.Marshal(runRequest{Params: params, Reason: strings.Join(reason, "; "), ApprovalTTL: approvalTTL(r.TTL)})
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, "/api/v1/actions/"+url.PathEscape(c.action)+"/runs", body, out)
}

// shownArguments is what the approver reads of a single call's arguments: the
// canonical text with invisible characters made visible, as on the password
// page. tooLarge is set when it would not fit the parameter or was too large
// to keep: Request refuses such a call, because the approver would decide
// blind. single is false for a time window.
func shownArguments(r unlock.ApprovalRequest) (text string, tooLarge, single bool) {
	if r.Minutes != 0 || r.Arguments == "" && r.ArgsSize == 0 {
		return "", false, false
	}
	text = unlock.EscapeInvisible(r.Arguments)
	if r.Arguments == "" || utf8.RuneCountInString(text) > unlock.MaxShownArguments {
		return "", true, true
	}
	return text, false, true
}

// rejectsParam reports whether approk refused the request because the action
// has no parameter of that name.
func rejectsParam(err error, param string) bool {
	he, ok := errors.AsType[*httpError](err)
	return ok && he.status == http.StatusBadRequest && slices.Contains(he.details, fmt.Sprintf("unknown parameter %q", param))
}

// Cancel asks approk to cancel the run (POST /api/v1/runs/{id}/cancel,
// permission "cancel" for own runs). A run that is already over or gone is
// not an error: the goal, no open run, is reached. A client without the
// right gets ErrCancelForbidden, a rejected token (401) gets
// ErrCancelUnauthorized, and an approk that does not know the route
// answers 404 and counts as "nothing to cancel".
func (c *Client) Cancel(ctx context.Context, run unlock.RunRef) error {
	err := c.do(ctx, http.MethodPost, "/api/v1/runs/"+url.PathEscape(run.ID)+"/cancel", nil, &struct{}{})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errStatus(http.StatusForbidden)):
		return ErrCancelForbidden
	case errors.Is(err, errStatus(http.StatusUnauthorized)):
		// approk did not accept the token at all (wrong, revoked or expired).
		// That is not a missing right and may be fixed, so it is retried.
		return fmt.Errorf("%w: approk rejected the client token (HTTP 401)", ErrCancelUnauthorized)
	case errors.Is(err, errStatus(http.StatusNotFound)), errors.Is(err, errStatus(http.StatusConflict)):
		return nil
	}
	return err
}

type runEnvelope struct {
	Run struct {
		ID        string            `json:"id"`
		ActionID  string            `json:"action_id"`
		Kind      string            `json:"kind"`
		Params    map[string]string `json:"params"`
		State     string            `json:"state"`
		CreatedAt time.Time         `json:"created_at"`
	} `json:"run"`
	// Approval is the approval record of the run. A run of an action that
	// needs no approval has none.
	Approval *approvalRecord `json:"approval"`
}

// approvalRecord is the part of approk's approval that MCPortal reads.
type approvalRecord struct {
	State     string `json:"state"`
	DecidedBy string `json:"decided_by"`
}

// decidedByUser is the prefix of approk's decided_by when a signed-in person
// decided.
const decidedByUser = "user:"

// approvedByPerson reports whether the run carries an approval that a person
// gave. A run can also succeed without one, when the action is set to
// "approval: none"; that must never unlock anything.
func approvedByPerson(a *approvalRecord) bool {
	return a != nil && a.State == "approved" && len(a.DecidedBy) > len(decidedByUser) && strings.HasPrefix(a.DecidedBy, decidedByUser)
}

// Reconcile reads the run back (GET /api/v1/runs/{id}). Only a fixed run
// of the unlock action in state "succeeded" that carries an approval given
// by a person counts as approved; its parameters are returned for the
// comparison with MCPortal's own record. A run that succeeded without such an
// approval (an action set to "approval: none") ends the request without a
// grant.
func (c *Client) Reconcile(ctx context.Context, run unlock.RunRef) (unlock.Outcome, error) {
	var env runEnvelope
	if err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+url.PathEscape(run.ID), nil, &env); err != nil {
		return unlock.Outcome{}, err
	}
	r := env.Run
	out := unlock.Outcome{Params: r.Params, CreatedAt: r.CreatedAt, Detail: "approk state " + r.State}
	if r.ID != run.ID || r.ActionID != c.action || r.Kind != "fixed" {
		out.Decision, out.Detail = unlock.Ended, "approk run is not a run of the unlock action"
		return out, nil
	}
	out.Decision = decision(r.State)
	if out.Decision == unlock.Approved && !approvedByPerson(env.Approval) {
		out.Decision, out.Detail = unlock.Ended, out.Detail+" without an approval by a person"
	}
	return out, nil
}

// ActionApproval returns the approval setting of the unlock action in approk
// ("required", "none" or "disabled"), read from GET /api/v1/actions/{id}.
func (c *Client) ActionApproval(ctx context.Context) (string, error) {
	var env struct {
		Summary struct {
			Approval string `json:"approval"`
		} `json:"summary"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/actions/"+url.PathEscape(c.action), nil, &env); err != nil {
		return "", err
	}
	if env.Summary.Approval == "" {
		// A 200 without the setting ({}, null, another service's JSON) is
		// not approk's answer.
		return "", fmt.Errorf("%w: %w", ErrUnavailable, errInvalid)
	}
	return env.Summary.Approval, nil
}

// decision maps approk's run states.
func decision(state string) unlock.Decision {
	switch state {
	case "pending_approval", "dry_run", "queued", "running":
		return unlock.Undecided
	case "succeeded":
		return unlock.Approved
	case "denied":
		return unlock.Rejected
	default: // expired, stale, cancelled, queued_timeout, interrupted, reverting, reverted, halted, ...
		return unlock.Ended
	}
}

type apiError struct {
	Code    string          `json:"code"`
	Details json.RawMessage `json:"details"`
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, rd)
	if err != nil {
		return fmt.Errorf("%w: build request", ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The error text may contain the URL or a host name; it is not
		// passed on.
		if isTLSFailure(err) {
			return fmt.Errorf("%w: %w", ErrUnavailable, errTLS)
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, errConnection)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		if ctx.Err() != nil {
			// approk sent its headers and then hung: no answer in time.
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, errUnreadable)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var ae apiError
		_ = json.Unmarshal(data, &ae) // the code is optional detail
		kind := ErrUnavailable
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusRequestTimeout {
			kind = ErrRefused
		}
		var details []string
		_ = json.Unmarshal(ae.Details, &details) // a list of problems of a refused request, else none
		return &httpError{kind: kind, status: resp.StatusCode, code: sanitizeCode(ae.Code), details: details}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, errInvalid)
	}
	return nil
}

// httpError is a non-2xx answer; it unwraps to ErrRefused or ErrUnavailable
// and matches errStatus(status).
type httpError struct {
	kind   error
	status int
	code   string
	// details are the problems approk names for a refused request. They
	// are only compared, never shown or logged.
	details []string
}

func (e *httpError) Error() string { return fmt.Sprintf("%s: HTTP %d %s", e.kind, e.status, e.code) }
func (e *httpError) Unwrap() error { return e.kind }
func (e *httpError) Is(target error) bool {
	switch target {
	case unlock.ErrRefusedForGood:
		return e.forGood()
	case unlock.ErrRefusedForNow:
		// Also 401: a wrong token may be put right.
		return e.kind == ErrRefused && !e.forGood()
	}
	s, ok := target.(errStatus)
	return ok && int(s) == e.status
}

// forGood reports whether approk would give the same answer to the same request
// again: the request is wrong, not allowed or about something that is not there.
func (e *httpError) forGood() bool {
	switch e.status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// errStatus is an errors.Is target for an HTTP status.
type errStatus int

func (e errStatus) Error() string { return "HTTP " + strconv.Itoa(int(e)) }

// sanitizeCode keeps an approk error code short and printable.
func sanitizeCode(code string) string {
	if len(code) > 40 {
		code = code[:40]
	}
	return strconv.Quote(code)
}
