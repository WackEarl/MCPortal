// Package unlock implements locked servers: unlock requests with codes,
// time-window and single-call grants, the gate before every forward, the
// sweeper and the binding of approvals from an approval service (approk).
package unlock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// Sentinel errors.
var (
	// ErrLocked: the call needs an unlock; see *LockedError.
	ErrLocked = errors.New("locked")
	// ErrDenied: the operator denied a request recently; see *CooldownError.
	ErrDenied = errors.New("unlock denied recently")
	// ErrNotAllowed: the request cannot be made this way.
	ErrNotAllowed = errors.New("unlock not allowed")
	// ErrArgumentsNotShown: a single call cannot be granted because its
	// arguments cannot be shown in full to whoever decides; see ShownInFull.
	ErrArgumentsNotShown = errors.New("the arguments of this call are too large to show")
)

// LockedError reports a locked call and the pending request that unlocks it.
type LockedError struct {
	Request store.UnlockRequest
	// Other is set when the pending request of the bot for this server is
	// for another call (only one request per bot and server is open).
	Other bool
	// ApprovalError is set when the approval service could not be asked.
	ApprovalError string
}

func (e *LockedError) Error() string { return "locked, unlock request " + e.Request.ID + " is pending" }

// Unwrap makes errors.Is(err, ErrLocked) work.
func (e *LockedError) Unwrap() error { return ErrLocked }

// CooldownError reports a recent denial.
type CooldownError struct{ Until time.Time }

func (e *CooldownError) Error() string {
	return "unlock denied, cooldown until " + e.Until.UTC().Format(time.RFC3339)
}

// Unwrap makes errors.Is(err, ErrDenied) work.
func (e *CooldownError) Unwrap() error { return ErrDenied }

// DeniedError reports that the operator denied the latest request for
// exactly this tool and that the bot has not been told so yet. It is
// returned once per denial, also when the cooldown is over; the next call
// may create a new request.
type DeniedError struct{ At time.Time }

func (e *DeniedError) Error() string {
	return "unlock denied at " + e.At.UTC().Format(time.RFC3339)
}

// Unwrap makes errors.Is(err, ErrDenied) work.
func (e *DeniedError) Unwrap() error { return ErrDenied }

// Bounds of the memory of told denials: a denial older than deniedMemory
// is not reported any more, and at most maxDeniedTold entries are kept.
const (
	deniedMemory  = time.Hour
	maxDeniedTold = 10000
)

type deniedKey struct{ bot, server, tool string }

// ApprovalRequest is what an approval service learns about a request:
// server, tool, duration, code and bot name and, for a single call, the
// arguments of the call.
type ApprovalRequest struct {
	RequestID string
	Server    string
	// Tool is the one tool of the request; empty if it names several (Tools).
	Tool string
	// Tools are the tools of a time window for more than one. An approval
	// service that cannot show all of them must refuse the request
	// (ErrToolsNotShown).
	Tools   []string
	Minutes int
	Code    string
	Bot     string
	// Arguments are the canonical arguments of a single call: the bytes that
	// are hashed and that the password page shows. Empty for a time window
	// and when they are too large to keep (see ArgsSize). They are only
	// shown to the approver; the grant stays bound to their hash.
	Arguments string
	// ArgsSize is the size of the canonical arguments in bytes; 0 for a
	// time window.
	ArgsSize int
	// Reason is what the bot said it needs the unlock for: bot-written text,
	// at most MaxReasonRunes characters, to be shown marked as the bot's own
	// words and with invisible characters made visible. Empty if none.
	Reason string
	// TTL is how long the request stays valid in MCPortal, so that the
	// approval service can end its approval at the same time.
	TTL time.Duration
}

// RunRef identifies a request at the approval service.
type RunRef struct {
	ID          string
	ApprovalURL string
}

// Decision of the approval service about a run.
type Decision int

// Decisions.
const (
	Undecided Decision = iota // still waiting or running
	Approved                  // approved and finished successfully
	Rejected                  // denied by a person
	Ended                     // ended without approval (expired, cancelled, failed)
)

// Outcome is the state of a run as reported by the approval service.
type Outcome struct {
	Decision Decision
	// Params are the parameters the run was approved with.
	Params map[string]string
	// CreatedAt is when the run was created at the approval service.
	CreatedAt time.Time
	// Detail names the state for logs and the audit.
	Detail string
}

// Approver is an approval service such as approk. Implementations must be
// safe for concurrent use.
type Approver interface {
	Request(ctx context.Context, req ApprovalRequest) (RunRef, error)
	Reconcile(ctx context.Context, run RunRef) (Outcome, error)
}

// Canceler is implemented by approvers that can cancel a run. Cancel must
// succeed (return nil) when the run is already over or gone, and return
// ErrCancelForbidden when the approver's client lacks the right.
type Canceler interface {
	Cancel(ctx context.Context, run RunRef) error
}

// ErrCancelForbidden means the approval service refuses to cancel runs for this
// client. It is permanent; MCPortal stops trying and says so once.
var ErrCancelForbidden = errors.New("approval client may not cancel runs")

// ErrCancelUnauthorized means the approval service did not accept the
// client's credentials (HTTP 401: wrong, revoked or expired token). Unlike a
// missing right it is not permanent, so MCPortal keeps trying within the
// retry window.
var ErrCancelUnauthorized = errors.New("approval service rejected the client credentials")

// What an Approver says about a refused request, besides its own errors. Any
// other failure may pass by itself and is tried again at the next sweep.
var (
	// ErrRefusedForGood: the approval service will never accept this request.
	ErrRefusedForGood = errors.New("approval request refused for good")
	// ErrRefusedForNow: the approval service refused the request and will
	// not accept it at once either, but may later.
	ErrRefusedForNow = errors.New("approval request refused for now")
	// ErrToolsNotShown: the approval service cannot show a list of tools, so
	// it is not asked about one.
	ErrToolsNotShown = errors.New("the approval service cannot show a list of tools")
)

// Limits returns the current unlock settings of a server: whether it is
// locked and its maxMinutes.
type Limits func(server string) (maxMinutes int, locked bool)

// Options configure a Service.
type Options struct {
	Store  *store.Store
	Clock  clock.Clock
	Logger *slog.Logger
	// Approver is optional; without it requests are decided through the CLI.
	Approver Approver
	Limits   Limits
	// MaxTools returns how many tools one request for a server may name now
	// (maxTools). nil allows config.MaxUnlockTools.
	MaxTools func(server string) int
	// ToolLocked says whether a tool of a server is locked. A time window
	// is refused for a tool that is not. nil accepts any tool name.
	ToolLocked func(server, tool string) bool
	// OnGrantsEnded is called (in its own goroutine, once per server and
	// tick) when grants of a server expired or were ended by a lowered limit,
	// so that it can be put to sleep. ended are the bots that lost a grant,
	// holders those that hold an active one now.
	OnGrantsEnded func(ctx context.Context, server string, ended, holders []string)

	RequestTTL      time.Duration // 30 min, validity of a pending request
	OnceTTL         time.Duration // 10 min, validity of a single-call grant
	Cooldown        time.Duration // 2 min after a denial
	SweepInterval   time.Duration // 5 s, sweeper and approval polling
	DefaultMinutes  int           // 60, duration if the bot names none (capped)
	ApproverTimeout time.Duration // 15 s per call to the approval service
	// CancelRetry is how long MCPortal keeps trying to cancel the run of a
	// request it ended when the approval service cannot be reached. Default 1 h.
	CancelRetry time.Duration
	// AuditRetentionDays is how long audit entries and requests that are over
	// are kept. 0 keeps them forever.
	AuditRetentionDays int
	// ClockSkew tolerates a clock difference to the approval service when
	// checking that a run was created after its request. Default 1 min.
	ClockSkew time.Duration
}

func (o *Options) defaults() {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Limits == nil {
		o.Limits = func(string) (int, bool) { return 0, false }
	}
	if o.MaxTools == nil {
		o.MaxTools = func(string) int { return config.MaxUnlockTools }
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.RequestTTL, 30*time.Minute)
	def(&o.OnceTTL, 10*time.Minute)
	def(&o.Cooldown, 2*time.Minute)
	def(&o.SweepInterval, 5*time.Second)
	def(&o.ApproverTimeout, 15*time.Second)
	def(&o.ClockSkew, time.Minute)
	def(&o.CancelRetry, time.Hour)
	if o.DefaultMinutes <= 0 {
		o.DefaultMinutes = 60
	}
}

// Service decides whether calls to locked servers may pass. Every check reads
// the store, so CLI changes act at once. What it keeps in memory only limits
// what is said again: to a bot about a denial, to the approval service about a
// request it refused.
type Service struct {
	opts Options
	log  *slog.Logger
	// cancelWarned limits the "no right to cancel" warning to one.
	cancelWarned atomic.Bool
	// authWarned limits the "credentials rejected" warning to one.
	authWarned atomic.Bool
	// deniedTold holds, per bot, server and tool, the decision time of the
	// denial the bot was last told about.
	deniedMu   sync.Mutex
	deniedTold map[deniedKey]time.Time
	// early holds runs that a callback named before submit had recorded
	// them.
	early earlyRuns
	// submits joins the submissions of one request, by request ID.
	submits singleflight.Group
	// submitting ends the running submissions with Run.
	submitting submissions
	// holds keeps refused requests from being submitted again and again.
	holds holds
	// retention limits how often old audit entries are deleted.
	retention retention
}

// New returns a Service.
func New(opts Options) *Service {
	opts.defaults()
	return &Service{opts: opts, log: opts.Logger, deniedTold: map[deniedKey]time.Time{}}
}

// Trigger says what made MCPortal read an approval back from the approval
// service.
type Trigger string

// Triggers of reading an approval back.
const (
	// TriggerCallback: the approval service posted a callback.
	TriggerCallback Trigger = "callback"
	// TriggerPolling: the periodic poll of the open requests found it.
	TriggerPolling Trigger = "polling"
	// triggerUnknown: the caller did not say.
	triggerUnknown Trigger = "unknown"
)

type triggerKey struct{}

// WithTrigger returns a context that tells ReconcileRun what made it read
// the approval back; the log line of a granted unlock names it.
func WithTrigger(ctx context.Context, t Trigger) context.Context {
	return context.WithValue(ctx, triggerKey{}, t)
}

func triggerOf(ctx context.Context) Trigger {
	if t, ok := ctx.Value(triggerKey{}).(Trigger); ok {
		return t
	}
	return triggerUnknown
}

// Call is a call to a locked tool.
type Call struct {
	Bot    string
	Server string
	Tool   string
	Args   json.RawMessage
}

// Admission tells how a call passed the gate.
type Admission uint8

const (
	// ViaWindow means the bot holds a time window for the tool; the window
	// stays valid for further calls.
	ViaWindow Admission = iota + 1
	// ViaSingleCall means the call uses up a single-call grant: the operator
	// approved this one call and nothing else. Admit has used it up, Check has
	// only found it.
	ViaSingleCall
)

// Gate is Admit for callers that only need the verdict.
func (s *Service) Gate(ctx context.Context, c Call) error {
	_, err := s.Admit(ctx, c)
	return err
}

// Admit lets a call to a locked tool pass (nil error) if the bot holds a
// time-window grant for this tool of the server or a single-call grant for
// exactly this tool and these arguments, which is then used up; the result
// says which of the two it was. Otherwise it returns a *CooldownError after a
// recent denial or a *LockedError with the pending request, creating a
// single-call request for this call if none is open.
func (s *Service) Admit(ctx context.Context, c Call) (Admission, error) {
	return s.admit(ctx, c, true)
}

// Check is Admit that does not use up a single-call grant: it says that the
// call would pass (ViaSingleCall for such a grant) and leaves the grant where
// it is. It exists for callers that need time between the verdict and the
// moment the call is sent, such as the start of a sleeping server: they call
// Admit again right before sending, which is the one step that two parallel
// calls cannot both win, so a call that never leaves MCPortal costs no
// approval. Everything else is as in Admit: a time window is written to the
// audit log as used, and a call without a grant creates or names the request.
func (s *Service) Check(ctx context.Context, c Call) (Admission, error) {
	return s.admit(ctx, c, false)
}

func (s *Service) admit(ctx context.Context, c Call, consume bool) (Admission, error) {
	_, window, err := s.windowUntil(ctx, c.Bot, c.Server, c.Tool)
	if err != nil {
		return 0, err
	}
	if window {
		s.audit(ctx, store.AuditEntry{Actor: c.Bot, Event: "grant_used", Bot: c.Bot, Server: c.Server, Tool: c.Tool, Detail: "kind=window"})
		return ViaWindow, nil
	}
	canon, hash, err := canonicalArgs(c.Args)
	if err != nil {
		return 0, err
	}
	var used bool
	if consume {
		used, err = s.opts.Store.ConsumeOnce(ctx, c.Bot, c.Server, c.Tool, hash)
	} else {
		used, err = s.opts.Store.HasOnce(ctx, c.Bot, c.Server, c.Tool, hash)
	}
	if err != nil {
		return 0, err
	}
	if used {
		return ViaSingleCall, nil
	}
	if err := s.denial(ctx, c); err != nil {
		return 0, err
	}
	r, _, err := s.opts.Store.CreateRequest(ctx, store.UnlockRequest{
		ID: newID(), Code: newCode(), Bot: c.Bot, Server: c.Server, Tool: c.Tool, ArgHash: hash, Minutes: 0,
		ExpiresAt: s.opts.Clock.Now().Add(s.opts.RequestTTL),
		Arguments: canon, ArgsSize: len(canon),
	})
	if err != nil {
		return 0, err
	}
	le := &LockedError{Request: r, Other: r.Minutes != 0 || r.Tool != c.Tool || r.ArgHash != hash}
	le.Request, le.ApprovalError = s.submit(ctx, r, false)
	return 0, le
}

func (s *Service) cooldown(ctx context.Context, bot, server string) error {
	at, ok, err := s.opts.Store.LastDenial(ctx, bot, server)
	if err != nil {
		return err
	}
	if until := at.Add(s.opts.Cooldown); ok && s.opts.Clock.Now().Before(until) {
		return &CooldownError{Until: until}
	}
	return nil
}

// denial returns a *CooldownError during the cooldown after a denial for
// bot+server, else a *DeniedError when the latest request for exactly this
// tool was denied within the last hour and the bot has not been told yet.
// Either answer counts as telling the bot, so the call after it may create
// a new request.
func (s *Service) denial(ctx context.Context, c Call) error {
	cooldown := s.cooldown(ctx, c.Bot, c.Server)
	if cooldown != nil && !errors.Is(cooldown, ErrDenied) {
		return cooldown
	}
	at, ok, err := s.opts.Store.LastDeniedCall(ctx, c.Bot, c.Server, c.Tool)
	if err != nil {
		return err
	}
	now := s.opts.Clock.Now()
	fresh := ok && now.Sub(at) < deniedMemory && s.markDenialTold(deniedKey{c.Bot, c.Server, c.Tool}, at, now)
	switch {
	case cooldown != nil:
		return cooldown
	case fresh:
		return &DeniedError{At: at}
	}
	return nil
}

// markDenialTold records that the bot learns about the denial decided at
// at and reports whether it had not been told before.
func (s *Service) markDenialTold(k deniedKey, at, now time.Time) bool {
	s.deniedMu.Lock()
	defer s.deniedMu.Unlock()
	if told, ok := s.deniedTold[k]; ok && !told.Before(at) {
		return false
	}
	if len(s.deniedTold) >= maxDeniedTold {
		for key, told := range s.deniedTold {
			if now.Sub(told) >= deniedMemory {
				delete(s.deniedTold, key)
			}
		}
		for key := range s.deniedTold {
			if len(s.deniedTold) < maxDeniedTold {
				break
			}
			delete(s.deniedTold, key)
		}
	}
	s.deniedTold[k] = at
	return true
}

// recordTimeout bounds each step that records a run (or reads the record), and
// the cancelling of a run that could not be recorded. It is not part of
// ApproverTimeout: an approval service that answers at the last moment must
// leave time to record its run.
const recordTimeout = 5 * time.Second

// submission is what every caller of a joined submit gets.
type submission struct {
	request store.UnlockRequest
	problem string
}

// submit asks the approval service about a request that has no run yet: a new
// one, or an open one whose submission failed before (again: the sweeper
// repeats it). Submissions of the same request at the same time are one: the
// others wait for it and share its result, a failure too, so that a request has
// one run and a slow approval service is not asked by one waiting call after
// the other. The submission is not cancelled with the bot's request: a
// half-submitted request would leave an approval behind that MCPortal does not
// know about. It ends with Run, whoever started it, so that a slow approval
// service does not hold the shutdown; all who wait for it get the problem.
func (s *Service) submit(ctx context.Context, r store.UnlockRequest, again bool) (store.UnlockRequest, string) {
	if s.opts.Approver == nil || r.RunID != "" {
		return r, ""
	}
	if r.Minutes == 0 && !ShownToApprover(r) {
		// An approver who cannot read the arguments would approve a call
		// blind, and the grant covers exactly these arguments.
		return r, "the arguments of this call are too large to show to an approver, so the approval service is not asked; the operator can decide on the password page or with the mcportal command"
	}
	v, _, _ := s.submits.Do(r.ID, func() (any, error) {
		ask, record, end, ok := s.submitting.begin(ctx)
		if !ok {
			return submission{r, notAsked}, nil
		}
		defer end()
		return s.submitOnce(ask, record, r, again), nil
	})
	out, _ := v.(submission)
	return out.request, out.problem
}

// notAsked is the problem of a request whose submission failed.
const notAsked = "the approval service could not be asked; the operator can still approve the request directly"

// notRecorded is the problem of a request whose run could not be recorded.
const notRecorded = "the approval request could not be recorded; the operator can still approve the request directly"

// submitOnce is one submission; submit makes sure that a request has only one
// at a time. r can be older than the request is by now, so the request is read
// again first: one that has a run or has ended is not submitted. ask and record
// are the contexts of submissions.begin: what the approval service has answered
// is recorded also when ask has ended meanwhile.
func (s *Service) submitOnce(ask, record context.Context, r store.UnlockRequest, again bool) submission {
	if problem, held := s.holds.problem(r.ID, s.opts.Clock.Now()); held {
		return submission{r, problem}
	}
	cur, err := s.currentRequest(ask, r.ID)
	switch {
	case err != nil:
		s.log.Error("reading the unlock request before asking for its approval failed", "request", r.ID, "error", err.Error())
		return submission{r, notAsked}
	case cur.RunID != "":
		r.RunID, r.ApprovalURL = cur.RunID, cur.ApprovalURL
		return submission{r, ""}
	case cur.State != store.StatePending || !cur.ExpiresAt.After(s.opts.Clock.Now()):
		return submission{r, "this unlock request was decided or has expired in the meantime, so nobody is asked about it; repeat the call"}
	}
	actx, cancel := context.WithTimeout(ask, s.opts.ApproverTimeout)
	defer cancel()
	run, err := s.opts.Approver.Request(actx, ApprovalRequest{
		RequestID: r.ID, Server: r.Server, Tool: r.Tool, Tools: r.Tools, Minutes: r.Minutes, Code: r.Code, Bot: r.Bot,
		Arguments: r.Arguments, ArgsSize: r.ArgsSize, Reason: r.Reason,
		TTL: r.ExpiresAt.Sub(s.opts.Clock.Now()),
	})
	if err != nil {
		s.log.Warn("approval request failed", "bot", r.Bot, "server", r.Server, "request", r.ID, "error", err.Error())
		switch {
		case errors.Is(err, ErrToolsNotShown):
			s.holds.add(r.ID, time.Time{}, toolsNotShown)
			return submission{r, toolsNotShown}
		case errors.Is(err, ErrRefusedForGood), errors.Is(err, ErrArgumentsNotShown):
			s.holds.add(r.ID, time.Time{}, refusedForGood)
			return submission{r, refusedForGood}
		case errors.Is(err, ErrRefusedForNow):
			s.holds.add(r.ID, s.opts.Clock.Now().Add(refusedPause), notAsked)
		}
		return submission{r, notAsked}
	}
	recorded, ok := s.recordRun(record, r.ID, run)
	if !ok {
		// Each attempt creates a run there and cancels it again, and an approver
		// hears of every one.
		s.holds.add(r.ID, s.opts.Clock.Now().Add(refusedPause), notRecorded)
		return submission{r, notRecorded}
	}
	r.RunID, r.ApprovalURL = recorded.ID, recorded.ApprovalURL
	if again {
		s.log.Info("unlock request submitted again", "request", r.ID)
	}
	s.reconcileEarly(actx, r.RunID)
	return submission{r, ""}
}

// currentRequest reads a request with a deadline of its own.
func (s *Service) currentRequest(ctx context.Context, id string) (store.UnlockRequest, error) {
	rctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	return s.opts.Store.GetRequest(rctx, id)
}

// recordRun records the run that the approval service created for a request
// and returns the run that counts for it. A run that MCPortal does not know
// about would stay open there, and its approval would unlock nothing, so a run
// that is not recorded is cancelled. ok is false when no run could be recorded.
//
// A request that ended while the approval service was asked still gets its run
// recorded: cancelEnded finds it by that and cancels it, with retries.
func (s *Service) recordRun(ctx context.Context, requestID string, run RunRef) (_ RunRef, ok bool) {
	sctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	if err := s.opts.Store.SetRun(sctx, requestID, run.ID, run.ApprovalURL); err != nil {
		s.log.Error("recording the approval run failed", "request", requestID, "error", err.Error())
		rctx, cancel := context.WithTimeout(ctx, recordTimeout)
		defer cancel()
		owner, err := s.opts.Store.RequestByRun(rctx, run.ID)
		switch {
		case err == nil && owner.ID == requestID:
			return run, true // recorded all the same
		case err == nil:
			// Cancelling it would take the approval away from that request.
			s.log.Error("the approval service named a run that belongs to another unlock request", "request", requestID, "run", run.ID, "owner", owner.ID)
			return RunRef{}, false
		}
		s.cancelOrphan(ctx, requestID, run)
		return RunRef{}, false
	}
	// Another process may have recorded a run first; that one counts.
	cur, err := s.currentRequest(ctx, requestID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.cancelOrphan(ctx, requestID, run)
	case err == nil && cur.RunID != run.ID:
		s.cancelOrphan(ctx, requestID, run)
		return RunRef{ID: cur.RunID, ApprovalURL: cur.ApprovalURL}, true
	}
	return run, true
}

// cancelOrphan cancels a run that no request has recorded. It is tried once:
// without a record there is nothing to retry from, and the run ends with the
// approval service's own expiry.
func (s *Service) cancelOrphan(ctx context.Context, requestID string, run RunRef) {
	c, ok := s.opts.Approver.(Canceler)
	if !ok {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	err := c.Cancel(cctx, run)
	switch {
	case err == nil:
		s.log.Info("approval run without a record cancelled", "request", requestID, "run", run.ID)
	case errors.Is(err, ErrCancelForbidden):
		s.warnCancelForbidden()
	case errors.Is(err, ErrCancelUnauthorized):
		s.warnCancelUnauthorized(requestID, err)
	default:
		s.log.Warn("cancelling an approval run without a record failed; it stays open until it expires", "request", requestID, "run", run.ID, "error", err.Error())
	}
}

// reconcileEarly applies the callback that named the run before it was
// recorded, if there was one. It runs after the run is recorded; see
// ReconcileRun for why no callback falls between the two. Failing to read
// the run back is not fatal: polling reads it back at the next sweep.
func (s *Service) reconcileEarly(ctx context.Context, runID string) {
	if !s.early.take(runID, s.opts.Clock.Now()) {
		return
	}
	// Only a callback leaves an early entry.
	if err := s.ReconcileRun(WithTrigger(ctx, TriggerCallback), runID); err != nil {
		s.log.Warn("applying an early approval callback failed; polling will retry", "run", runID, "error", err.Error())
	}
}

// Ask is a bot's request_unlock.
type Ask struct {
	Bot    string
	Server string
	// Tool is the tool the time window is for. It or Tools is required: the
	// window covers this tool and no other.
	Tool string
	// Tools names several tools for one request, at most maxTools of the
	// server; nil if Tool is used. A list of one is the same as Tool.
	Tools []string
	// Minutes is the wished duration; nil means the default (60, capped).
	Minutes *int
	// Reason is the optional text of the bot about what it needs the unlock
	// for (see CleanReason). It is kept only with a new request: when a
	// request is already open, that one stays as it is.
	Reason string
}

// Status answers request_unlock.
type Status struct {
	// Granted is set when the bot already holds a time-window grant for the
	// tool, or for every tool of the list; UnlockedUntil is then the end of the
	// first one to end.
	Granted       bool
	UnlockedUntil time.Time
	Request       store.UnlockRequest
	Capped        bool // the wished duration was capped to maxMinutes
	// Other is set when the pending request is not the one asked for (a
	// request for another tool or list, or for a single call): only one request per
	// bot and server is open at a time.
	Other         bool
	ApprovalError string
}

// RequestUnlock returns the bot's active time window for the tool or the
// pending request for the server, creating one for the tool if none is open.
// The tool is required and must be locked (a wildcard is no tool). A request
// for several tools is one request: the operator grants all of them or none.
func (s *Service) RequestUnlock(ctx context.Context, a Ask) (Status, error) {
	maxMinutes, locked := s.opts.Limits(a.Server)
	if !locked {
		return Status{}, fmt.Errorf("%w: server %q is not locked", ErrNotAllowed, a.Server)
	}
	minutes := min(s.opts.DefaultMinutes, maxMinutes)
	if a.Minutes != nil {
		minutes = *a.Minutes
	}
	var st Status
	if minutes > maxMinutes {
		s.log.Info("unlock duration capped", "bot", a.Bot, "server", a.Server, "wished", minutes, "maxMinutes", maxMinutes)
		minutes, st.Capped = maxMinutes, true
	}
	if minutes <= 0 {
		return Status{}, fmt.Errorf("%w: single-call unlocks are requested by calling the tool itself", ErrNotAllowed)
	}
	tools, err := s.askedTools(a)
	if err != nil {
		return Status{}, err
	}
	reason, err := CleanReason(a.Reason)
	if err != nil {
		return Status{}, err
	}
	until, ok, err := s.allWindowsUntil(ctx, a.Bot, a.Server, tools)
	if err != nil {
		return Status{}, err
	}
	if ok {
		return Status{Granted: true, UnlockedUntil: until}, nil
	}
	if err := s.cooldown(ctx, a.Bot, a.Server); err != nil {
		return Status{}, err
	}
	next := store.UnlockRequest{
		ID: newID(), Code: newCode(), Bot: a.Bot, Server: a.Server, Minutes: minutes,
		ExpiresAt: s.opts.Clock.Now().Add(s.opts.RequestTTL), Reason: reason,
	}
	if len(tools) == 1 {
		next.Tool = tools[0]
	} else {
		next.Tools = tools
	}
	r, created, err := s.opts.Store.CreateRequest(ctx, next)
	if err != nil {
		return Status{}, err
	}
	st.Request, st.ApprovalError = s.submit(ctx, r, false)
	st.Other = !created && (r.Minutes == 0 || !sameTools(r.AllTools(), tools))
	return st, nil
}

// askedTools returns the tools that a asks for, each of them checked: one, or
// the list.
func (s *Service) askedTools(a Ask) ([]string, error) {
	tools := []string{a.Tool}
	if a.Tools != nil {
		if a.Tool != "" {
			return nil, fmt.Errorf("%w: give \"tool\" or \"tools\", not both", ErrNotAllowed)
		}
		if err := CheckToolList(a.Tools, s.opts.MaxTools(a.Server)); err != nil {
			return nil, err
		}
		tools = a.Tools
	}
	for _, tool := range tools {
		if err := s.checkTool(a.Server, tool); err != nil {
			return nil, err
		}
	}
	return tools, nil
}

// allWindowsUntil returns when the first of the bot's time windows for tools
// ends; ok is false unless it holds one for each of them.
func (s *Service) allWindowsUntil(ctx context.Context, bot, server string, tools []string) (first time.Time, ok bool, _ error) {
	for i, tool := range tools {
		until, ok, err := s.windowUntil(ctx, bot, server, tool)
		if err != nil || !ok {
			return time.Time{}, false, err
		}
		if i == 0 || until.Before(first) {
			first = until
		}
	}
	return first, true, nil
}

// checkTool refuses a time window for no tool, for a wildcard, and (when the
// tool filter is known) for a tool that is not locked.
func (s *Service) checkTool(server, tool string) error {
	switch {
	case tool == "":
		return fmt.Errorf("%w: a time window covers the tools it names, so a tool is required", ErrNotAllowed)
	case strings.Contains(tool, "*"):
		return fmt.Errorf("%w: \"tool\" must be the name of one tool, not a pattern", ErrNotAllowed)
	case s.opts.ToolLocked != nil && !s.opts.ToolLocked(server, tool):
		return fmt.Errorf("%w: tool %q of server %q is not locked; call it directly", ErrNotAllowed, tool, server)
	}
	return nil
}

// Revoke ends grants for server on the operator's behalf: those of bot, or
// of all bots if bot is empty.
func (s *Service) Revoke(ctx context.Context, bot, server, actor string) (int, error) {
	return s.opts.Store.RevokeGrants(ctx, bot, server, actor)
}

// MaxMinutes returns the server's maxMinutes and whether it is locked.
func (s *Service) MaxMinutes(server string) (int, bool) { return s.opts.Limits(server) }

// Lock ends the bot's grants for server. It never unlocks anything.
func (s *Service) Lock(ctx context.Context, bot, server string) (int, error) {
	return s.opts.Store.RevokeGrants(ctx, bot, server, bot)
}

// UnlockedUntil returns the end of the bot's time-window grant for tool of
// server.
func (s *Service) UnlockedUntil(ctx context.Context, bot, server, tool string) (time.Time, bool, error) {
	return s.windowUntil(ctx, bot, server, tool)
}

// Windows returns the bot's active time windows for server, one per tool,
// as the current limits allow them.
func (s *Service) Windows(ctx context.Context, bot, server string) ([]store.ToolWindow, error) {
	grants, err := s.opts.Store.ActiveWindows(ctx, bot, server, "")
	if err != nil {
		return nil, err
	}
	limit, now := s.windowLimit(server), s.opts.Clock.Now()
	until := map[string]time.Time{}
	for _, g := range grants {
		if end := clampedEnd(g, limit); end.After(now) && end.After(until[g.Tool]) {
			until[g.Tool] = end
		}
	}
	out := make([]store.ToolWindow, 0, len(until))
	for _, tool := range slices.Sorted(maps.Keys(until)) {
		out = append(out, store.ToolWindow{Tool: tool, Until: until[tool]})
	}
	return out, nil
}

// windowLimit is the longest a time window of server may last now: the
// current maxMinutes, or nothing once the server has no unlock settings or
// allows single calls only.
func (s *Service) windowLimit(server string) time.Duration {
	maxMinutes, locked := s.opts.Limits(server)
	if !locked || maxMinutes <= 0 {
		return 0
	}
	return time.Duration(maxMinutes) * time.Minute
}

// clampedEnd is the end of window g under limit: its stored end, or at most
// limit after it began.
func clampedEnd(g store.Grant, limit time.Duration) time.Time {
	if capped := g.CreatedAt.Add(limit); capped.Before(g.ExpiresAt) {
		return capped
	}
	return g.ExpiresAt
}

// windowUntil returns the end of the bot's time-window grant for tool of
// server as the current settings allow it. A window is granted with the maxMinutes of
// that moment; if the configuration was reloaded with a lower limit (or
// without unlock settings) since, the window ends at most that limit after
// it began, so that a lowered limit acts at once.
func (s *Service) windowUntil(ctx context.Context, bot, server, tool string) (time.Time, bool, error) {
	if tool == "" {
		return time.Time{}, false, nil // a window covers one tool
	}
	windows, err := s.opts.Store.ActiveWindows(ctx, bot, server, tool)
	if err != nil {
		return time.Time{}, false, err
	}
	limit, now := s.windowLimit(server), s.opts.Clock.Now()
	var until time.Time
	for _, g := range windows {
		if end := clampedEnd(g, limit); end.After(now) && end.After(until) {
			until = end
		}
	}
	return until, !until.IsZero(), nil
}

// clampWindows applies the current limits to the stored windows, so that the
// overview shows what is allowed and the sweeper's expiry fires at the right
// time. It returns whose windows ended.
func (s *Service) clampWindows(ctx context.Context) []store.BotServer {
	grants, err := s.opts.Store.ListGrants(ctx)
	if err != nil {
		s.log.Error("listing grants to apply the limits failed", "error", err.Error())
		return nil
	}
	seen := map[string]bool{}
	var ended []store.BotServer
	for _, g := range grants {
		if g.Kind != store.KindWindow || seen[g.Server] {
			continue
		}
		seen[g.Server] = true
		limit := s.windowLimit(g.Server)
		gone, shortened, err := s.opts.Store.ClampWindows(ctx, g.Server, limit)
		if err != nil {
			s.log.Error("applying the limit of a server to its time windows failed", "server", g.Server, "error", err.Error())
			continue
		}
		if len(gone)+shortened > 0 {
			s.log.Info("time windows cut to the current limit of the server", "server", g.Server, "botsEnded", len(gone), "shortened", shortened, "maxMinutes", int(limit/time.Minute))
		}
		ended = append(ended, gone...)
	}
	return ended
}

// Decide grants or denies a pending request from the operator (CLI or
// password page). minutes overrides the requested duration (capped to
// maxMinutes); for a single-call request it grants a time window instead
// of the single call, for the same tool. nil keeps the request as it is.
func (s *Service) Decide(ctx context.Context, requestID string, grant bool, minutes *int, via, actor string) (store.UnlockRequest, error) {
	r, err := s.opts.Store.GetRequest(ctx, requestID)
	if err != nil {
		return r, err
	}
	d := store.Decision{RequestID: requestID, Grant: grant, Via: via, Actor: actor}
	// Only a pending request is checked: a decided or expired one has lost its
	// arguments (or, if the sweep has not ended it yet, is past its end) and
	// must answer "not pending", which the store does.
	if grant && r.State == store.StatePending && r.ExpiresAt.After(s.opts.Clock.Now()) {
		if problem := s.listProblem(r); problem != "" {
			if err := s.opts.Store.EndRequest(ctx, r.ID, via, "not granted: "+problem); err != nil {
				return r, err
			}
			return r, fmt.Errorf("%w: %s; the request has ended and the bot has to ask again", ErrNotAllowed, problem)
		}
		window := r.Minutes > 0 || minutes != nil && *minutes > 0
		if problem := s.noEffect(r.Server, window); problem != "" {
			return r, fmt.Errorf("%w: %s", ErrNotAllowed, problem)
		}
		// A single call is bound to its arguments; nobody may grant it
		// without having been able to read them.
		if !window && !ShownInFull(r) {
			return r, ErrArgumentsNotShown
		}
	}
	if grant {
		d.Duration, d.Detail = s.duration(r, minutes)
		d.Window = r.Minutes == 0 && minutes != nil && *minutes > 0
	}
	return s.opts.Store.Decide(ctx, d)
}

// listProblem says why the list of tools of r cannot be granted any more under
// the current settings, or "": it is longer than maxTools, or one of its tools
// is not locked. Nothing is granted in part, so the request ends then, whichever
// way the approval comes. A request for one tool has no such problem.
func (s *Service) listProblem(r store.UnlockRequest) string {
	if len(r.Tools) == 0 {
		return ""
	}
	if limit := s.opts.MaxTools(r.Server); len(r.Tools) > limit {
		return fmt.Sprintf("the request names %d tools, but server %q allows only %d in one request now", len(r.Tools), r.Server, limit)
	}
	for _, tool := range r.Tools {
		if s.opts.ToolLocked != nil && !s.opts.ToolLocked(r.Server, tool) {
			return fmt.Sprintf("tool %q of server %q is not locked any more", tool, r.Server)
		}
	}
	return ""
}

// noEffect says why a grant for server would change nothing, or "": the server
// is not locked (any more), or a time window would end at once.
func (s *Service) noEffect(server string, window bool) string {
	maxMinutes, locked := s.opts.Limits(server)
	switch {
	case !locked:
		return fmt.Sprintf("server %q is not locked, so a grant would change nothing", server)
	case window && maxMinutes <= 0:
		return fmt.Sprintf("server %q allows single calls only, so a time window would end at once", server)
	}
	return ""
}

// duration returns the grant duration for r, capped to the server's
// current maxMinutes.
func (s *Service) duration(r store.UnlockRequest, override *int) (time.Duration, string) {
	if r.Minutes == 0 && (override == nil || *override <= 0) {
		return s.opts.OnceTTL, "single call"
	}
	minutes := r.Minutes
	if override != nil && *override > 0 {
		minutes = *override
	}
	if maxMinutes, locked := s.opts.Limits(r.Server); locked && minutes > maxMinutes {
		s.log.Info("unlock duration capped", "server", r.Server, "request", r.ID, "minutes", minutes, "maxMinutes", maxMinutes)
		minutes = maxMinutes
	}
	return time.Duration(minutes) * time.Minute, "minutes=" + strconv.Itoa(minutes)
}

// GrantInAdvance creates a time-window grant for one tool without a request
// (CLI or password page; via is "cli" or "password").
func (s *Service) GrantInAdvance(ctx context.Context, bot, server, tool string, minutes int, via, actor string) (store.Grant, error) {
	maxMinutes, locked := s.opts.Limits(server)
	if !locked {
		return store.Grant{}, fmt.Errorf("%w: server %q is not locked", ErrNotAllowed, server)
	}
	if minutes <= 0 || minutes > maxMinutes {
		return store.Grant{}, fmt.Errorf("%w: minutes must be between 1 and %d for server %q", ErrNotAllowed, maxMinutes, server)
	}
	if err := s.checkTool(server, tool); err != nil {
		return store.Grant{}, err
	}
	return s.opts.Store.GrantWindow(ctx, newID(), bot, server, tool, time.Duration(minutes)*time.Minute, via, actor)
}

// ReconcileRun checks the run of a pending request at the approval service
// and applies its outcome. Runs of requests that are no longer pending are
// ignored, so every run grants at most once.
//
// A callback can arrive before submit has recorded the run it belongs to,
// because the run ID only exists once the approval service has answered.
// Such an unknown run is remembered briefly (earlyRuns) and applied when
// submit records it. The run is remembered first and looked up again
// afterwards: a submit that recorded the run in between is then found by
// the second lookup, and one that records it later finds the entry. If both
// read the run back, the second read changes nothing: a request is decided
// once. A run that is never recorded expires. The entry holds no decision:
// the outcome always comes from the approval service and is checked against
// MCPortal's own record.
func (s *Service) ReconcileRun(ctx context.Context, runID string) error {
	r, err := s.opts.Store.RequestByRun(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		s.early.add(runID, s.opts.Clock.Now())
		r, err = s.opts.Store.RequestByRun(ctx, runID)
		if errors.Is(err, store.ErrNotFound) {
			s.log.Debug("approval for a run not recorded yet kept for a moment", "run", runID)
			return nil
		}
		s.early.take(runID, s.opts.Clock.Now()) // recorded meanwhile: handled here
	}
	if err != nil {
		return err
	}
	if r.State != store.StatePending || s.opts.Approver == nil {
		return nil
	}
	out, err := s.opts.Approver.Reconcile(ctx, RunRef{ID: runID, ApprovalURL: r.ApprovalURL})
	if err != nil {
		return err
	}
	return s.apply(ctx, r, out)
}

func (s *Service) apply(ctx context.Context, r store.UnlockRequest, out Outcome) error {
	var err error
	switch out.Decision {
	case Undecided:
		return nil
	case Approved:
		if r.Minutes == 0 && !ShownToApprover(r) {
			// Not asked for since arguments of this size are not shown, but
			// a run from before that may exist. Nobody saw the call.
			s.log.Warn("approval of a single call whose arguments were not shown; not granted", "bot", r.Bot, "server", r.Server, "request", r.ID)
			err = s.opts.Store.EndRequest(ctx, r.ID, "approk", "approval refused: the arguments of the call were not shown in full")
			break
		}
		if problem := s.mismatch(r, out); problem != "" {
			s.log.Warn("approval does not match the request; not granted", "bot", r.Bot, "server", r.Server, "request", r.ID, "problem", problem)
			err = s.opts.Store.EndRequest(ctx, r.ID, "approk", "approval did not match: "+problem)
			break
		}
		if problem := s.listProblem(r); problem != "" {
			s.log.Warn("approval of a list of tools that is not allowed any more; not granted", "bot", r.Bot, "server", r.Server, "request", r.ID, "problem", problem)
			err = s.opts.Store.EndRequest(ctx, r.ID, "approk", "not granted: "+problem)
			break
		}
		if problem := s.noEffect(r.Server, r.Minutes > 0); problem != "" {
			// Left open, the sweeper would read the same run again and again.
			s.log.Warn("approval would have no effect; not granted", "bot", r.Bot, "server", r.Server, "request", r.ID, "problem", problem)
			err = s.opts.Store.EndRequest(ctx, r.ID, "approk", "approval without effect: "+problem)
			break
		}
		d := store.Decision{RequestID: r.ID, Grant: true, Via: "approk", Actor: "approk"}
		d.Duration, d.Detail = s.duration(r, nil)
		_, err = s.opts.Store.Decide(ctx, d)
		if err == nil {
			s.log.Info("unlock granted", "via", "approk", "trigger", string(triggerOf(ctx)), "kind", r.GrantKind(),
				"bot", r.Bot, "server", r.Server, "tool", r.ToolNames(), "request", r.ID)
		}
	case Rejected:
		_, err = s.opts.Store.Decide(ctx, store.Decision{RequestID: r.ID, Via: "approk", Actor: "approk", Detail: out.Detail})
	default:
		s.log.Info("approval ended without a grant", "bot", r.Bot, "server", r.Server, "request", r.ID, "detail", out.Detail)
		err = s.opts.Store.EndRequest(ctx, r.ID, "approk", out.Detail)
	}
	if errors.Is(err, store.ErrNotPending) {
		return nil // another decision won
	}
	return err
}

// mismatch compares the approved parameters with MCPortal's own record.
// Duration and binding always come from the record, never from approk.
func (s *Service) mismatch(r store.UnlockRequest, out Outcome) string {
	want := map[string]string{
		"server": r.Server, "minutes": strconv.Itoa(r.Minutes), "tool": r.Tool, "tools": strings.Join(r.Tools, ToolSeparator), "code": r.Code, "bot": r.Bot,
	}
	for k, v := range want {
		if out.Params[k] != v {
			return "parameter " + k
		}
	}
	if out.CreatedAt.Before(r.CreatedAt.Add(-s.opts.ClockSkew)) {
		return "run is older than the request"
	}
	return ""
}

// Run sweeps expired requests and grants and polls the approval service
// for open requests every SweepInterval until ctx is done. Callbacks only
// make the decision faster; polling alone is enough. When ctx is done the
// running submissions end too, those of calls included, and later ones are
// refused; Run returns once they are over, so the store can be closed then. A
// Service therefore runs once.
func (s *Service) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.submitting.wait()
	defer s.submitting.stop()
	// Also at once: the sweep below may be waiting for a submission itself.
	defer context.AfterFunc(ctx, s.submitting.stop)()
	t := s.opts.Clock.NewTimer(s.opts.SweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C():
		}
		s.tick(ctx, &wg)
		t.Reset(s.opts.SweepInterval)
	}
}

// tick runs one sweep and one poll. Goroutines started for OnGrantsEnded
// and for the retention sweep are added to wg.
func (s *Service) tick(ctx context.Context, wg *sync.WaitGroup) {
	ended, err := s.opts.Store.Sweep(ctx)
	if err != nil {
		s.log.Error("unlock sweep failed", "error", err.Error())
	}
	s.grantsEndedAsync(ctx, wg, append(ended, s.clampWindows(ctx)...))
	s.pruneAsync(ctx, wg)
	if s.opts.Approver == nil {
		return
	}
	s.cancelEnded(ctx)
	held := s.holds.ids() // before the list, see holds.forget
	pending, err := s.opts.Store.ListRequests(ctx, true)
	if err != nil {
		s.log.Error("listing open unlock requests failed", "error", err.Error())
		return
	}
	s.holds.forget(held, pending)
	for _, r := range pending {
		if ctx.Err() != nil || !r.ExpiresAt.After(s.opts.Clock.Now()) {
			continue
		}
		if r.RunID == "" {
			// The submission failed before (approval service down); try
			// again so the approval does not wait for the bot's next call.
			s.submit(ctx, r, true)
			continue
		}
		pctx, cancel := context.WithTimeout(WithTrigger(ctx, TriggerPolling), s.opts.ApproverTimeout)
		if err := s.ReconcileRun(pctx, r.RunID); err != nil {
			s.log.Warn("polling the approval failed", "request", r.ID, "error", err.Error())
		}
		cancel()
	}
}

// cancelBatch bounds the cancels of one tick.
const cancelBatch = 20

// cancelEnded tells the approval service to cancel the runs of requests that
// MCPortal ended itself (expired, denied or granted by the operator here,
// bot revoked). Without it the run stays open there, and an approval some
// time later looks like a success although nothing is unlocked. It is
// best effort: failures are retried for CancelRetry, then dropped (the run
// ends with the service's own expiry).
func (s *Service) cancelEnded(ctx context.Context) {
	c, ok := s.opts.Approver.(Canceler)
	if !ok {
		return
	}
	list, err := s.opts.Store.ListCancelable(ctx, cancelBatch)
	if err != nil {
		s.log.Error("listing ended unlock requests failed", "error", err.Error())
		return
	}
	for _, r := range list {
		if ctx.Err() != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, s.opts.ApproverTimeout)
		err := c.Cancel(cctx, RunRef{ID: r.RunID, ApprovalURL: r.ApprovalURL})
		cancel()
		switch {
		case err == nil:
		case errors.Is(err, ErrCancelForbidden):
			s.warnCancelForbidden()
		case ctx.Err() != nil:
			return
		case errors.Is(err, ErrCancelUnauthorized) && s.opts.Clock.Now().Sub(r.DecidedAt) <= s.opts.CancelRetry:
			s.warnCancelUnauthorized(r.ID, err)
			continue
		case s.opts.Clock.Now().Sub(r.DecidedAt) > s.opts.CancelRetry:
			s.log.Warn("giving up cancelling the approval run", "request", r.ID, "error", err.Error())
		default:
			s.log.Debug("cancelling the approval run failed, will retry", "request", r.ID, "error", err.Error())
			continue
		}
		if err := s.opts.Store.MarkCancelDone(ctx, r.ID); err != nil {
			s.log.Error("recording the cancelled run failed", "request", r.ID, "error", err.Error())
		}
	}
}

// warnCancelForbidden says once that the approval client may not cancel runs.
func (s *Service) warnCancelForbidden() {
	if !s.cancelWarned.Swap(true) {
		s.log.Warn("the approval client has no right to cancel runs; ended requests stay open there until they expire (approk client add ... --cancel)")
	}
}

// warnCancelUnauthorized says once that the approval service rejected
// MCPortal's credentials.
func (s *Service) warnCancelUnauthorized(requestID string, err error) {
	if !s.authWarned.Swap(true) {
		s.log.Warn("the approval service rejected MCPortal's credentials (401) when cancelling a run; check the approk token; runs of ended requests are retried", "request", requestID, "error", err.Error())
	}
}

// grantsEnded tells OnGrantsEnded, once per server, which bots lost a grant
// and which still hold one.
func (s *Service) grantsEnded(ctx context.Context, ended []store.BotServer) {
	bots := map[string][]string{}
	for _, p := range ended {
		if !slices.Contains(bots[p.Server], p.Bot) {
			bots[p.Server] = append(bots[p.Server], p.Bot)
		}
	}
	for _, server := range slices.Sorted(maps.Keys(bots)) {
		holders, err := s.opts.Store.GrantHolders(ctx, server)
		if err != nil {
			s.log.Error("reading the grants of a server after an unlock ended failed", "server", server, "error", err.Error())
			continue
		}
		s.opts.OnGrantsEnded(ctx, server, bots[server], holders)
	}
}

func (s *Service) grantsEndedAsync(ctx context.Context, wg *sync.WaitGroup, ended []store.BotServer) {
	if s.opts.OnGrantsEnded == nil || len(ended) == 0 {
		return
	}
	// Putting a server to sleep waits for its running calls; the sweeper
	// must not wait for that. The goroutine ends with OnGrantsEnded, which
	// ends with ctx.
	wg.Go(func() { s.grantsEnded(ctx, ended) })
}

func (s *Service) audit(ctx context.Context, e store.AuditEntry) {
	if err := s.opts.Store.Audit(ctx, e); err != nil {
		s.log.Error("writing the audit log failed", "event", e.Event, "error", err.Error())
	}
}
