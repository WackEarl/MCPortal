package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Errors of the unlock repository.
var (
	// ErrToolRequired: a time-window grant needs the tool it is bound to.
	ErrToolRequired = errors.New("a time window needs a tool")

	// ErrNotPending: the request is not (or no longer) pending; another
	// decision won or it expired.
	ErrNotPending = errors.New("request is not pending")
)

// Request states.
const (
	StatePending = "pending"
	StateGranted = "granted"
	StateDenied  = "denied"
	StateExpired = "expired"
)

// Grant kinds.
const (
	KindWindow = "window" // bot + server + tool, until expiry
	KindOnce   = "once"   // bot + server + tool + argument hash, one call
)

// UnlockRequest is a bot's request to unlock a server.
type UnlockRequest struct {
	ID      string
	Code    string
	Bot     string
	Server  string
	Tool    string
	ArgHash string // set for single-call requests
	// Minutes is the requested duration; 0 means only one call.
	Minutes     int
	State       string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	DecidedAt   time.Time
	DecidedVia  string
	RunID       string // approk run, if any
	ApprovalURL string
	// Arguments of a single-call request (canonical JSON), kept only while
	// the request is pending and only up to MaxStoredArguments bytes;
	// ArgsSize is their full size, so a larger value means "not stored".
	Arguments string
	ArgsSize  int
	// Reason is what the bot said it needs the unlock for (request_unlock).
	// It is bot-written text and must be escaped where it is shown.
	Reason string
}

// MaxStoredArguments is the largest argument text kept for the password
// page (8 KiB).
const MaxStoredArguments = 8 << 10

// Grant is an active unlock.
type Grant struct {
	ID        string
	Kind      string
	Bot       string
	Server    string
	Tool      string
	ArgHash   string
	CreatedAt time.Time
	ExpiresAt time.Time
	RequestID string
	Via       string
}

// GrantKind returns the kind of grant that approving the request as it
// stands creates: a request for minutes is a time window, one for a single
// call is bound to its tool and arguments.
func (r UnlockRequest) GrantKind() string {
	if r.Minutes > 0 {
		return KindWindow
	}
	return KindOnce
}

// AuditEntry is one line of the audit log.
type AuditEntry struct {
	At        time.Time
	Actor     string
	Event     string
	Bot       string
	Server    string
	Tool      string
	RequestID string
	Detail    string
}

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) audit(ctx context.Context, db execer, e AuditEntry) error {
	if e.At.IsZero() {
		e.At = s.clock.Now()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO audit (at, actor, event, bot, server, tool, request_id, detail)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, ms(e.At), e.Actor, e.Event, e.Bot, e.Server, e.Tool, e.RequestID, e.Detail)
	if err != nil {
		return fmt.Errorf("write audit: %w", err)
	}
	return nil
}

// Audit writes one audit entry. A zero At is the store's current time.
func (s *Store) Audit(ctx context.Context, e AuditEntry) error { return s.audit(ctx, s.db, e) }

// ListAudit returns the newest audit entries, newest first; only those of
// bot if it is not empty.
func (s *Store) ListAudit(ctx context.Context, limit int, bot string) ([]AuditEntry, error) {
	q, args := `SELECT at, actor, event, bot, server, tool, request_id, detail FROM audit`, []any{}
	if bot != "" {
		q, args = q+` WHERE bot = ?`, append(args, bot)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list audit: %w", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&at, &e.Actor, &e.Event, &e.Bot, &e.Server, &e.Tool, &e.RequestID, &e.Detail); err != nil {
			return nil, fmt.Errorf("list audit: %w", err)
		}
		e.At = fromMS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AuditPage returns one page of the audit log, newest first, and whether
// older entries exist. offset skips that many of the newest entries.
func (s *Store) AuditPage(ctx context.Context, limit, offset int) ([]AuditEntry, bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, actor, event, bot, server, tool, request_id, detail
		FROM audit ORDER BY id DESC LIMIT ? OFFSET ?`, limit+1, offset)
	if err != nil {
		return nil, false, fmt.Errorf("list audit: %w", err)
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&at, &e.Actor, &e.Event, &e.Bot, &e.Server, &e.Tool, &e.RequestID, &e.Detail); err != nil {
			return nil, false, fmt.Errorf("list audit: %w", err)
		}
		e.At = fromMS(at)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("list audit: %w", err)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

const requestCols = `id, code, bot, server, tool, arg_hash, minutes, state, created_at, expires_at,
	decided_at, decided_via, COALESCE(approk_run_id, ''), approval_url, arguments, args_size, reason`

type scanner interface{ Scan(dest ...any) error }

func scanRequest(row scanner) (UnlockRequest, error) {
	var r UnlockRequest
	var created, expires, decided int64
	err := row.Scan(&r.ID, &r.Code, &r.Bot, &r.Server, &r.Tool, &r.ArgHash, &r.Minutes, &r.State,
		&created, &expires, &decided, &r.DecidedVia, &r.RunID, &r.ApprovalURL, &r.Arguments, &r.ArgsSize, &r.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("read unlock request: %w", err)
	}
	r.CreatedAt, r.ExpiresAt, r.DecidedAt = fromMS(created), fromMS(expires), fromMS(decided)
	return r, nil
}

// expireDue marks the due pending requests (of one bot+server, or all if
// bot is empty) as expired and audits them.
func (s *Store) expireDue(ctx context.Context, tx *sql.Tx, bot, server string) error {
	now := ms(s.clock.Now())
	q := `SELECT ` + requestCols + ` FROM unlock_requests WHERE state = 'pending' AND expires_at <= ?`
	args := []any{now}
	if bot != "" {
		q += ` AND bot = ? AND server = ?`
		args = append(args, bot, server)
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("find expired requests: %w", err)
	}
	var due []UnlockRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range due {
		if _, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ? WHERE id = ? AND state = 'pending'`, now, r.ID); err != nil {
			return fmt.Errorf("expire request: %w", err)
		}
		if err := s.audit(ctx, tx, AuditEntry{Actor: "mcportal", Event: "expired", Bot: r.Bot, Server: r.Server, Tool: r.Tool, RequestID: r.ID}); err != nil {
			return err
		}
	}
	return nil
}

// CreateRequest stores r as a pending request unless bot+server already has
// one; then that one is returned and created is false. The exception is a
// time window for the tool of an open single-call request: it replaces that
// request (see supersede), in the same transaction. Due requests are
// expired first. CreatedAt is the store's current time; r.ExpiresAt must be
// set by the caller.
func (s *Store) CreateRequest(ctx context.Context, r UnlockRequest) (_ UnlockRequest, created bool, _ error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, false, fmt.Errorf("create request: %w", err)
	}
	defer tx.Rollback()
	if err := s.expireDue(ctx, tx, r.Bot, r.Server); err != nil {
		return r, false, err
	}
	existing, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestCols+` FROM unlock_requests
		WHERE bot = ? AND server = ? AND state = 'pending'`, r.Bot, r.Server))
	switch {
	case err == nil && supersedes(existing, r):
		if err := s.supersede(ctx, tx, existing, r); err != nil {
			return r, false, err
		}
	case err == nil:
		return existing, false, tx.Commit()
	case !errors.Is(err, ErrNotFound):
		return r, false, err
	}
	r.State, r.CreatedAt = StatePending, s.clock.Now()
	if len(r.Arguments) > MaxStoredArguments {
		r.Arguments = ""
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO unlock_requests (id, code, bot, server, tool, arg_hash, minutes, state, created_at, expires_at, arguments, args_size, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?, ?)`,
		r.ID, r.Code, r.Bot, r.Server, r.Tool, r.ArgHash, r.Minutes, ms(r.CreatedAt), ms(r.ExpiresAt), r.Arguments, r.ArgsSize, r.Reason); err != nil {
		return r, false, fmt.Errorf("create request: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: r.Bot, Event: "request_created", Bot: r.Bot, Server: r.Server, Tool: r.Tool, RequestID: r.ID,
		Detail: fmt.Sprintf("minutes=%d", r.Minutes)}); err != nil {
		return r, false, err
	}
	if err := tx.Commit(); err != nil {
		return r, false, fmt.Errorf("create request: %w", err)
	}
	return r, true, nil
}

// supersedes reports whether the new request replaces the open one: a time
// window (minutes > 0) for the tool of an open single-call request (minutes
// 0) of the same bot and server. Anything else leaves the open request as it
// is.
func supersedes(open, next UnlockRequest) bool {
	return open.Minutes == 0 && next.Minutes > 0 && open.Tool == next.Tool && open.Bot == next.Bot && open.Server == next.Server
}

// supersede ends the open single-call request that next replaces, in the
// transaction that stores next. It is expired (decided_via superseded, no
// new state), audited with the code of next, and marked as cancelled so that
// MCPortal does not cancel its approval run: an approval that arrives for it
// later grants nothing, because only a pending request can be granted.
func (s *Store) supersede(ctx context.Context, tx *sql.Tx, old, next UnlockRequest) error {
	res, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ?, decided_via = 'superseded', approk_cancel_done = 1
		WHERE id = ? AND state = 'pending'`, ms(s.clock.Now()), old.ID)
	if err != nil {
		return fmt.Errorf("supersede request: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("supersede request: the open request changed: %w", ErrNotPending)
	}
	return s.audit(ctx, tx, AuditEntry{Actor: next.Bot, Event: "unlock_superseded", Bot: old.Bot, Server: old.Server, Tool: old.Tool, RequestID: old.ID, Detail: next.Code})
}

// SetRun records the approk run of a request. A run that is already
// recorded stays: it is the one the operator can approve.
func (s *Store) SetRun(ctx context.Context, requestID, runID, approvalURL string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE unlock_requests SET approk_run_id = ?, approval_url = ? WHERE id = ? AND approk_run_id IS NULL`,
		runID, approvalURL, requestID); err != nil {
		return fmt.Errorf("record approk run: %w", err)
	}
	return nil
}

// GetRequest returns a request by ID.
func (s *Store) GetRequest(ctx context.Context, id string) (UnlockRequest, error) {
	return scanRequest(s.db.QueryRowContext(ctx, `SELECT `+requestCols+` FROM unlock_requests WHERE id = ?`, id))
}

// RequestByRun returns the request of an approk run.
func (s *Store) RequestByRun(ctx context.Context, runID string) (UnlockRequest, error) {
	return scanRequest(s.db.QueryRowContext(ctx, `SELECT `+requestCols+` FROM unlock_requests WHERE approk_run_id = ?`, runID))
}

// ListRequests returns requests, newest first; only pending ones if
// pendingOnly.
func (s *Store) ListRequests(ctx context.Context, pendingOnly bool) ([]UnlockRequest, error) {
	q := `SELECT ` + requestCols + ` FROM unlock_requests`
	if pendingOnly {
		q += ` WHERE state = 'pending'`
	}
	q += ` ORDER BY created_at DESC LIMIT 200`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("list requests: %w", err)
	}
	defer rows.Close()
	var out []UnlockRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Grant changes reported to the observer.
const (
	GrantGranted = "granted" // a grant was created
	GrantExpired = "expired" // a grant ended by time
	GrantRevoked = "revoked" // a grant was ended by the operator, the bot or a revoked token
)

// GrantEvent describes one change of a grant. It never contains the hash of
// tool arguments.
type GrantEvent struct {
	Change    string // GrantGranted, GrantExpired or GrantRevoked
	Kind      string // KindWindow or KindOnce
	Bot       string
	Server    string
	Tool      string
	Via       string // how it was granted: approk, password, cli
	Actor     string // who ended it (revoked only)
	RequestID string
	ExpiresAt time.Time // granted only
}

// GrantObserver is told about grant changes after they are committed. It
// runs on the caller's goroutine and must not block.
type GrantObserver func(GrantEvent)

// SetGrantObserver sets (or, with nil, removes) the observer.
func (s *Store) SetGrantObserver(o GrantObserver) {
	if o == nil {
		s.observer.Store(nil)
		return
	}
	s.observer.Store(&o)
}

func (s *Store) notify(evs ...GrantEvent) {
	if o := s.observer.Load(); o != nil {
		for _, e := range evs {
			(*o)(e)
		}
	}
}

// Decision decides a pending request.
type Decision struct {
	RequestID string
	Grant     bool
	// Duration of a time-window grant, or the validity of a single-call
	// grant. Only used when Grant is set.
	Duration time.Duration
	Via      string // approk, cli, password
	Actor    string
	Detail   string
	// Window turns a single-call request into a time-window grant (the
	// operator chose a duration instead of "only this call").
	Window bool
}

// Decide moves a pending, not yet expired request to granted or denied and
// creates the grant, atomically: exactly one decision wins, every other
// gets ErrNotPending.
func (s *Store) Decide(ctx context.Context, d Decision) (UnlockRequest, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UnlockRequest{}, fmt.Errorf("decide request: %w", err)
	}
	defer tx.Rollback()
	now := s.clock.Now()
	state := StateDenied
	if d.Grant {
		state = StateGranted
	}
	res, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = ?, decided_at = ?, decided_via = ?
		WHERE id = ? AND state = 'pending' AND expires_at > ?`, state, ms(now), d.Via, d.RequestID, ms(now))
	if err != nil {
		return UnlockRequest{}, fmt.Errorf("decide request: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return UnlockRequest{}, ErrNotPending
	}
	r, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestCols+` FROM unlock_requests WHERE id = ?`, d.RequestID))
	if err != nil {
		return r, err
	}
	event := "denied"
	if d.Grant {
		event = "granted_via_" + d.Via
		g := Grant{ID: d.RequestID, Kind: KindWindow, Bot: r.Bot, Server: r.Server, Tool: r.Tool, RequestID: r.ID, Via: d.Via}
		if r.Minutes == 0 && !d.Window {
			g.Kind, g.ArgHash = KindOnce, r.ArgHash
		}
		if g.Kind == KindWindow && g.Tool == "" {
			return r, ErrToolRequired // rolls back: the request stays pending
		}
		if err := s.insertGrant(ctx, tx, g, now, now.Add(d.Duration)); err != nil {
			return r, err
		}
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: d.Actor, Event: event, Bot: r.Bot, Server: r.Server, Tool: r.Tool, RequestID: r.ID, Detail: d.Detail}); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, fmt.Errorf("decide request: %w", err)
	}
	if d.Grant {
		ev := GrantEvent{Change: GrantGranted, Kind: KindWindow, Bot: r.Bot, Server: r.Server, Tool: r.Tool, Via: d.Via, RequestID: r.ID, ExpiresAt: now.Add(d.Duration)}
		if r.Minutes == 0 && !d.Window {
			ev.Kind = KindOnce
		}
		s.notify(ev)
	}
	return r, nil
}

// ListCancelable returns up to limit requests that MCPortal ended itself
// while their run at the approval service may still be open, oldest first.
// Requests decided by the approval service are not in it.
func (s *Store) ListCancelable(ctx context.Context, limit int) ([]UnlockRequest, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+requestCols+` FROM unlock_requests
		WHERE approk_cancel_done = 0 AND state != 'pending' AND COALESCE(approk_run_id, '') != '' AND decided_via != 'approk'
		ORDER BY decided_at LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list cancelable requests: %w", err)
	}
	defer rows.Close()
	var out []UnlockRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkCancelDone records that the run of a request needs no more cancel
// attempts.
func (s *Store) MarkCancelDone(ctx context.Context, requestID string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE unlock_requests SET approk_cancel_done = 1 WHERE id = ?`, requestID); err != nil {
		return fmt.Errorf("mark cancel done: %w", err)
	}
	return nil
}

// EndRequest ends a pending request without a decision (expired at the
// approval service, or its approval did not match).
func (s *Store) EndRequest(ctx context.Context, requestID, actor, detail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("end request: %w", err)
	}
	defer tx.Rollback()
	now := ms(s.clock.Now())
	res, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ?, decided_via = ? WHERE id = ? AND state = 'pending'`, now, actor, requestID)
	if err != nil {
		return fmt.Errorf("end request: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotPending
	}
	r, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestCols+` FROM unlock_requests WHERE id = ?`, requestID))
	if err != nil {
		return err
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: "expired", Bot: r.Bot, Server: r.Server, Tool: r.Tool, RequestID: r.ID, Detail: detail}); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) insertGrant(ctx context.Context, db execer, g Grant, created, expires time.Time) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO grants (id, kind, bot, server, tool, arg_hash, created_at, expires_at, request_id, via)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.Kind, g.Bot, g.Server, g.Tool, g.ArgHash, ms(created), ms(expires), g.RequestID, g.Via); err != nil {
		return fmt.Errorf("create grant: %w", err)
	}
	return nil
}

// GrantWindow creates a time-window grant for one tool without a request
// (unlock in advance through the CLI or the password page).
func (s *Store) GrantWindow(ctx context.Context, id, bot, server, tool string, d time.Duration, via, actor string) (Grant, error) {
	if tool == "" {
		return Grant{}, ErrToolRequired
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Grant{}, fmt.Errorf("create grant: %w", err)
	}
	defer tx.Rollback()
	now := s.clock.Now()
	g := Grant{ID: id, Kind: KindWindow, Bot: bot, Server: server, Tool: tool, Via: via, CreatedAt: now, ExpiresAt: now.Add(d)}
	if err := s.insertGrant(ctx, tx, g, now, g.ExpiresAt); err != nil {
		return g, err
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "granted_via_" + via, Bot: bot, Server: server, Tool: tool,
		Detail: fmt.Sprintf("minutes=%d", int(d/time.Minute))}); err != nil {
		return g, err
	}
	if err := tx.Commit(); err != nil {
		return g, fmt.Errorf("create grant: %w", err)
	}
	s.notify(GrantEvent{Change: GrantGranted, Kind: KindWindow, Bot: bot, Server: server, Tool: tool, Via: via, ExpiresAt: g.ExpiresAt})
	return g, nil
}

// WindowUntil returns the end of the bot's active time-window grant for
// tool of server. An empty tool matches nothing, so a window without a tool
// (one written by an older version) never opens a call.
func (s *Store) WindowUntil(ctx context.Context, bot, server, tool string) (time.Time, bool, error) {
	if tool == "" {
		return time.Time{}, false, nil
	}
	var until sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(expires_at) FROM grants
		WHERE bot = ? AND server = ? AND tool = ? AND kind = 'window' AND expires_at > ?`, bot, server, tool, ms(s.clock.Now())).Scan(&until)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read grants: %w", err)
	}
	if !until.Valid {
		return time.Time{}, false, nil
	}
	return fromMS(until.Int64), true, nil
}

// ToolWindow is the active time window of a bot for one tool.
type ToolWindow struct {
	Tool  string
	Until time.Time
}

// Windows returns the bot's active time windows for server, one per tool,
// sorted by tool name.
func (s *Store) Windows(ctx context.Context, bot, server string) ([]ToolWindow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tool, MAX(expires_at) FROM grants
		WHERE bot = ? AND server = ? AND tool != '' AND kind = 'window' AND expires_at > ?
		GROUP BY tool ORDER BY tool`, bot, server, ms(s.clock.Now()))
	if err != nil {
		return nil, fmt.Errorf("read grants: %w", err)
	}
	defer rows.Close()
	var out []ToolWindow
	for rows.Next() {
		var w ToolWindow
		var until int64
		if err := rows.Scan(&w.Tool, &until); err != nil {
			return nil, fmt.Errorf("read grants: %w", err)
		}
		w.Until = fromMS(until)
		out = append(out, w)
	}
	return out, rows.Err()
}

// ActiveWindows returns the active time-window grants of bot for tool of
// server; an empty tool means every tool of the server.
func (s *Store) ActiveWindows(ctx context.Context, bot, server, tool string) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, bot, server, tool, arg_hash, created_at, expires_at, request_id, via
		FROM grants WHERE bot = ? AND server = ? AND (? = '' OR tool = ?) AND tool != '' AND kind = 'window' AND expires_at > ?
		ORDER BY expires_at`, bot, server, tool, tool, ms(s.clock.Now()))
	if err != nil {
		return nil, fmt.Errorf("read grants: %w", err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var created, expires int64
		if err := rows.Scan(&g.ID, &g.Kind, &g.Bot, &g.Server, &g.Tool, &g.ArgHash, &created, &expires, &g.RequestID, &g.Via); err != nil {
			return nil, fmt.Errorf("read grants: %w", err)
		}
		g.CreatedAt, g.ExpiresAt = fromMS(created), fromMS(expires)
		out = append(out, g)
	}
	return out, rows.Err()
}

// BotServer names the grants of one bot for one server.
type BotServer struct{ Bot, Server string }

// ClampWindows makes the active time-window grants of server fit a limit
// that was lowered after they were granted: a window ends at most limit after
// it began. Windows that already lasted the limit are ended; with limit <= 0 (the
// server allows single calls only, or is not locked any more) all of them
// end. It returns whose windows were ended (each bot once) and how many were
// shortened.
func (s *Store) ClampWindows(ctx context.Context, server string, limit time.Duration) (ended []BotServer, shortened int, _ error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("clamp grants: %w", err)
	}
	defer tx.Rollback()
	now := ms(s.clock.Now())
	maxMS := limit.Milliseconds()
	q, args := `DELETE FROM grants WHERE server = ? AND kind = 'window' AND expires_at > ?`, []any{server, now}
	if maxMS > 0 {
		q, args = q+` AND created_at + ? <= ?`, append(args, maxMS, now)
	}
	gone, err := deleteReturning(ctx, tx, q+` RETURNING kind, bot, server, tool, via, request_id`, args, "mcportal")
	if err != nil {
		return nil, 0, fmt.Errorf("clamp grants: %w", err)
	}
	if n := len(gone); n > 0 {
		if err := s.audit(ctx, tx, AuditEntry{Actor: "mcportal", Event: "grant_revoked", Server: server,
			Detail: fmt.Sprintf("grants=%d reason=the limit of the server was lowered", n)}); err != nil {
			return nil, 0, err
		}
	}
	if maxMS > 0 {
		res, err := tx.ExecContext(ctx, `UPDATE grants SET expires_at = created_at + ? WHERE server = ? AND kind = 'window' AND expires_at > created_at + ?`, maxMS, server, maxMS)
		if err != nil {
			return nil, 0, fmt.Errorf("clamp grants: %w", err)
		}
		n, _ := res.RowsAffected()
		shortened = int(n)
		if shortened > 0 {
			if err := s.audit(ctx, tx, AuditEntry{Actor: "mcportal", Event: "grant_shortened", Server: server,
				Detail: fmt.Sprintf("grants=%d maxMinutes=%d", shortened, int(limit/time.Minute))}); err != nil {
				return nil, 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("clamp grants: %w", err)
	}
	s.notify(gone...)
	for _, e := range gone {
		if p := (BotServer{Bot: e.Bot, Server: e.Server}); !slices.Contains(ended, p) {
			ended = append(ended, p)
		}
	}
	return ended, shortened, nil
}

// HasOnce reports whether a matching single-call grant exists. It uses
// nothing up and decides nothing: a caller that acts on the answer must
// still call ConsumeOnce, which is the only step that two concurrent calls
// cannot both win.
func (s *Store) HasOnce(ctx context.Context, bot, server, tool, argHash string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM grants WHERE bot = ? AND server = ? AND kind = 'once' AND tool = ? AND arg_hash = ? AND expires_at > ? LIMIT 1`,
		bot, server, tool, argHash, ms(s.clock.Now())).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up grant: %w", err)
	}
	return true, nil
}

// ConsumeOnce uses up a matching single-call grant. It reports whether one
// existed; two concurrent calls never consume the same grant.
func (s *Store) ConsumeOnce(ctx context.Context, bot, server, tool, argHash string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("consume grant: %w", err)
	}
	defer tx.Rollback()
	var id, requestID string
	err = tx.QueryRowContext(ctx, `DELETE FROM grants WHERE id = (
			SELECT id FROM grants WHERE bot = ? AND server = ? AND kind = 'once' AND tool = ? AND arg_hash = ? AND expires_at > ?
			ORDER BY expires_at LIMIT 1)
		RETURNING id, request_id`, bot, server, tool, argHash, ms(s.clock.Now())).Scan(&id, &requestID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("consume grant: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: bot, Event: "grant_used", Bot: bot, Server: server, Tool: tool, RequestID: requestID}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("consume grant: %w", err)
	}
	return true, nil
}

// LastDenial returns when the latest denial for bot+server was decided.
func (s *Store) LastDenial(ctx context.Context, bot, server string) (time.Time, bool, error) {
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(decided_at) FROM unlock_requests WHERE bot = ? AND server = ? AND state = 'denied'`,
		bot, server).Scan(&at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read denials: %w", err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return fromMS(at.Int64), true, nil
}

// LastDeniedCall returns when the latest denial of a request of bot for
// tool on server was decided.
func (s *Store) LastDeniedCall(ctx context.Context, bot, server, tool string) (time.Time, bool, error) {
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(decided_at) FROM unlock_requests WHERE bot = ? AND server = ? AND tool = ? AND state = 'denied'`,
		bot, server, tool).Scan(&at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read denials: %w", err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return fromMS(at.Int64), true, nil
}

// RevokeGrants ends all grants of bot for server (all bots if bot is
// empty) and returns how many there were.
func (s *Store) RevokeGrants(ctx context.Context, bot, server, actor string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("revoke grants: %w", err)
	}
	defer tx.Rollback()
	q, args := `DELETE FROM grants WHERE server = ?`, []any{server}
	if bot != "" {
		q, args = q+` AND bot = ?`, append(args, bot)
	}
	gone, err := deleteReturning(ctx, tx, q+` RETURNING kind, bot, server, tool, via, request_id`, args, actor)
	if err != nil {
		return 0, fmt.Errorf("revoke grants: %w", err)
	}
	if n := len(gone); n > 0 {
		if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: "grant_revoked", Bot: bot, Server: server, Detail: fmt.Sprintf("grants=%d", n)}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("revoke grants: %w", err)
	}
	s.notify(gone...)
	return len(gone), nil
}

// deleteReturning runs a DELETE of grants with a RETURNING clause (kind,
// bot, server, tool, via, request_id) and describes the rows as revoked.
func deleteReturning(ctx context.Context, tx *sql.Tx, q string, args []any, actor string) ([]GrantEvent, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantEvent
	for rows.Next() {
		e := GrantEvent{Change: GrantRevoked, Actor: actor}
		if err := rows.Scan(&e.Kind, &e.Bot, &e.Server, &e.Tool, &e.Via, &e.RequestID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListGrants returns the active grants.
func (s *Store) ListGrants(ctx context.Context) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, bot, server, tool, arg_hash, created_at, expires_at, request_id, via
		FROM grants WHERE expires_at > ? ORDER BY expires_at`, ms(s.clock.Now()))
	if err != nil {
		return nil, fmt.Errorf("list grants: %w", err)
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var created, expires int64
		if err := rows.Scan(&g.ID, &g.Kind, &g.Bot, &g.Server, &g.Tool, &g.ArgHash, &created, &expires, &g.RequestID, &g.Via); err != nil {
			return nil, fmt.Errorf("list grants: %w", err)
		}
		g.CreatedAt, g.ExpiresAt = fromMS(created), fromMS(expires)
		out = append(out, g)
	}
	return out, rows.Err()
}

// GrantHolders returns the bots that hold an active grant for server, sorted.
func (s *Store) GrantHolders(ctx context.Context, server string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT bot FROM grants WHERE server = ? AND expires_at > ? ORDER BY bot`, server, ms(s.clock.Now()))
	if err != nil {
		return nil, fmt.Errorf("read grants: %w", err)
	}
	defer rows.Close()
	var bots []string
	for rows.Next() {
		var bot string
		if err := rows.Scan(&bot); err != nil {
			return nil, fmt.Errorf("read grants: %w", err)
		}
		bots = append(bots, bot)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read grants: %w", err)
	}
	return bots, nil
}

// deliveryRetention is how long approk delivery IDs are kept.
const deliveryRetention = 24 * time.Hour

// Sweep expires due requests, deletes expired grants and old delivery IDs.
// It returns whose grants expired: each pair of bot and server once.
func (s *Store) Sweep(ctx context.Context) ([]BotServer, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("sweep: %w", err)
	}
	defer tx.Rollback()
	if err := s.expireDue(ctx, tx, "", ""); err != nil {
		return nil, err
	}
	now := s.clock.Now()
	rows, err := tx.QueryContext(ctx, `DELETE FROM grants WHERE expires_at <= ? RETURNING kind, bot, server, tool, via, request_id`, ms(now))
	if err != nil {
		return nil, fmt.Errorf("sweep grants: %w", err)
	}
	type ended struct{ kind, bot, server, tool, via, requestID string }
	var gone []ended
	for rows.Next() {
		var e ended
		if err := rows.Scan(&e.kind, &e.bot, &e.server, &e.tool, &e.via, &e.requestID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("sweep grants: %w", err)
		}
		gone = append(gone, e)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("sweep grants: %w", err)
	}
	var pairs []BotServer
	for _, e := range gone {
		if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: "mcportal", Event: "grant_expired", Bot: e.bot, Server: e.server, Tool: e.tool, RequestID: e.requestID,
			Detail: "kind=" + e.kind}); err != nil {
			return nil, err
		}
		if p := (BotServer{Bot: e.bot, Server: e.server}); !slices.Contains(pairs, p) {
			pairs = append(pairs, p)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM approk_deliveries WHERE received_at <= ?`, ms(now.Add(-deliveryRetention))); err != nil {
		return nil, fmt.Errorf("sweep deliveries: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("sweep: %w", err)
	}
	for _, e := range gone {
		s.notify(GrantEvent{Change: GrantExpired, Kind: e.kind, Bot: e.bot, Server: e.server, Tool: e.tool, Via: e.via, RequestID: e.requestID})
	}
	return pairs, nil
}

// DeliveryKnown reports whether an approk delivery ID was processed.
func (s *Store) DeliveryKnown(ctx context.Context, id string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approk_deliveries WHERE id = ?`, id).Scan(&n); err != nil {
		return false, fmt.Errorf("read deliveries: %w", err)
	}
	return n > 0, nil
}

// LastDelivery returns when the newest approk delivery was received; ok is
// false when there is none.
func (s *Store) LastDelivery(ctx context.Context) (t time.Time, ok bool, err error) {
	var at sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(received_at) FROM approk_deliveries`).Scan(&at); err != nil {
		return time.Time{}, false, fmt.Errorf("read deliveries: %w", err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(at.Int64), true, nil
}

// RecordDelivery remembers a processed approk delivery ID.
func (s *Store) RecordDelivery(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO approk_deliveries (id, received_at) VALUES (?, ?)`, id, ms(s.clock.Now())); err != nil {
		return fmt.Errorf("record delivery: %w", err)
	}
	return nil
}
