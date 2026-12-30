package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrExists is returned when a record already exists.
var ErrExists = errors.New("already exists")

// Client is a bot with its token hash.
type Client struct {
	Name       string
	TokenHash  string // hex SHA-256 of the token
	Prefix     string // first characters of the token, for lookup and display
	CreatedAt  time.Time
	LastUsedAt time.Time
	Disabled   bool
}

const clientCols = `name, token_hash, prefix, created_at, last_used_at, disabled`

func scanClient(row scanner) (Client, error) {
	var c Client
	var created, used int64
	var disabled int
	err := row.Scan(&c.Name, &c.TokenHash, &c.Prefix, &created, &used, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("read client: %w", err)
	}
	c.CreatedAt, c.LastUsedAt, c.Disabled = fromMS(created), fromMS(used), disabled == 1
	return c, nil
}

// CreateClient stores a new bot. A disabled bot of the same name is
// replaced; an active one gives ErrExists.
func (s *Store) CreateClient(ctx context.Context, name, tokenHash, prefix, actor string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	defer tx.Rollback()
	c, err := scanClient(tx.QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients WHERE name = ?`, name))
	switch {
	case err == nil && !c.Disabled:
		return ErrExists
	case err != nil && !errors.Is(err, ErrNotFound):
		return err
	}
	now := s.clock.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO clients (name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (name) DO UPDATE SET token_hash = excluded.token_hash, prefix = excluded.prefix,
			created_at = excluded.created_at, last_used_at = 0, disabled = 0`,
		name, tokenHash, prefix, ms(now)); err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	// Rows that a run wrote under this name while it was not an active bot
	// (for example during a rename) must not pass to the new bot.
	gone, _, err := endBotState(ctx, tx, name, now)
	if err != nil {
		return fmt.Errorf("create client: end stray state: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "token_created", Bot: name, Detail: "prefix=" + prefix}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create client: %w", err)
	}
	s.notify(endedEvents(gone, GrantRevoked, actor)...)
	return nil
}

// endBotState ends the unlock grants of a bot name and expires its pending
// unlock requests. It returns the ended grants and the number of requests.
func endBotState(ctx context.Context, tx *sql.Tx, name string, now time.Time) ([]Grant, int64, error) {
	gone, err := deleteReturning(ctx, tx, `DELETE FROM grants WHERE bot = ? RETURNING `+goneCols, []any{name})
	if err != nil {
		return nil, 0, fmt.Errorf("end grants: %w", err)
	}
	requests, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ? WHERE bot = ? AND state = 'pending'`, ms(now), name)
	if err != nil {
		return nil, 0, fmt.Errorf("end requests: %w", err)
	}
	r, _ := requests.RowsAffected()
	return gone, r, nil
}

// RenameResult is what RenameClient moved or ended.
type RenameResult struct {
	Grants   int // grants that now belong to the new name
	Requests int // open requests of the old name that were expired
}

// RenameClient gives an active bot a new name; its token (hash, prefix, times)
// stays. In one transaction: the unlock grants and the recorded access follow
// the bot, its open unlock requests expire (the approval run carries the old
// name, so a later approval must grant nothing), finished requests and the
// audit stay under the old name, and two audit entries (token_renamed) tell
// of it. ErrNotFound: old is not an active bot; ErrExists: any record of the
// new name exists, also a revoked one, so that the history of a name is never
// mixed. Nothing changes on an error.
func (s *Store) RenameClient(ctx context.Context, oldName, newName, actor string) (RenameResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: %w", err)
	}
	defer tx.Rollback()
	var taken int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE name = ?`, newName).Scan(&taken); err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: %w", err)
	}
	if taken > 0 {
		return RenameResult{}, ErrExists
	}
	now := s.clock.Now()
	// What was left under the new name, without a bot, must not be inherited.
	stray, _, err := endBotState(ctx, tx, newName, now)
	if err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE clients SET name = ? WHERE name = ? AND disabled = 0`, newName, oldName)
	if err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return RenameResult{}, ErrNotFound
	}
	requests, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ? WHERE bot = ? AND state = 'pending'`, ms(now), oldName)
	if err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: end requests: %w", err)
	}
	grants, err := tx.ExecContext(ctx, `UPDATE grants SET bot = ? WHERE bot = ?`, newName, oldName)
	if err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: move grants: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM access_state WHERE bot = ?`, newName); err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: move access state: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE access_state SET bot = ? WHERE bot = ?`, newName, oldName); err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: move access state: %w", err)
	}
	out := RenameResult{}
	g, _ := grants.RowsAffected()
	r, _ := requests.RowsAffected()
	out.Grants, out.Requests = int(g), int(r)
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "token_renamed", Bot: oldName,
		Detail: fmt.Sprintf("to=%s grants=%d requests=%d", newName, out.Grants, out.Requests)}); err != nil {
		return RenameResult{}, err
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "token_renamed", Bot: newName, Detail: "from=" + oldName}); err != nil {
		return RenameResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return RenameResult{}, fmt.Errorf("token_renamed: %w", err)
	}
	s.notify(endedEvents(stray, GrantRevoked, actor)...)
	return out, nil
}

// EnsureResult is what EnsureClient found or did.
type EnsureResult int

// Results of EnsureClient.
const (
	// ClientCreated: the bot did not exist and was created.
	ClientCreated EnsureResult = iota
	// ClientUnchanged: an active bot with this very token exists.
	ClientUnchanged
	// ClientOtherToken: an active bot of this name exists with another
	// token; it was left alone.
	ClientOtherToken
	// ClientRevoked: the bot was revoked; it stays revoked.
	ClientRevoked
)

// ErrTokenInUse means the token already belongs to another bot, active or
// revoked.
var ErrTokenInUse = errors.New("the token already belongs to another bot")

// EnsureClient makes sure a bot exists, without ever changing or
// re-enabling one: only a name that is not in the table gets a record. It
// is what startup provisioning uses, so it can run at every start. The token of
// another bot is refused (ErrTokenInUse), also when that bot is revoked: a
// revoked token never works again.
func (s *Store) EnsureClient(ctx context.Context, name, tokenHash, prefix, actor string) (EnsureResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("ensure client: %w", err)
	}
	defer tx.Rollback()
	c, err := scanClient(tx.QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients WHERE name = ?`, name))
	switch {
	case err == nil && c.Disabled:
		return ClientRevoked, nil
	case err == nil && subtle.ConstantTimeCompare([]byte(c.TokenHash), []byte(tokenHash)) == 1:
		return ClientUnchanged, nil
	case err == nil:
		return ClientOtherToken, nil
	case !errors.Is(err, ErrNotFound):
		return 0, err
	}
	other, err := scanClient(tx.QueryRowContext(ctx, `SELECT `+clientCols+` FROM clients WHERE token_hash = ?`, tokenHash))
	switch {
	case err == nil && other.Disabled:
		return 0, fmt.Errorf("%w, the revoked bot %q; a revoked token cannot be used again, create a new one", ErrTokenInUse, other.Name)
	case err == nil:
		return 0, ErrTokenInUse
	case !errors.Is(err, ErrNotFound):
		return 0, fmt.Errorf("ensure client: %w", err)
	}
	now := s.clock.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO clients (name, token_hash, prefix, created_at) VALUES (?, ?, ?, ?)`,
		name, tokenHash, prefix, ms(now)); err != nil {
		return 0, fmt.Errorf("ensure client: %w", err)
	}
	// As in CreateClient: the new bot inherits nothing that is left under its
	// name.
	gone, _, err := endBotState(ctx, tx, name, now)
	if err != nil {
		return 0, fmt.Errorf("ensure client: end stray state: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "token_created", Bot: name, Detail: "prefix=" + prefix}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("ensure client: %w", err)
	}
	s.notify(endedEvents(gone, GrantRevoked, actor)...)
	return ClientCreated, nil
}

// RotateClient replaces the token of an active bot; the old token stops
// working at once.
func (s *Store) RotateClient(ctx context.Context, name, tokenHash, prefix, actor string) error {
	return s.updateClient(ctx, name, actor, "token_rotated", "prefix="+prefix,
		`UPDATE clients SET token_hash = ?, prefix = ?, last_used_at = 0 WHERE name = ? AND disabled = 0`, tokenHash, prefix, name)
}

// RevokeClient disables a bot; its token stops working at once. The
// record stays for the audit. The bot's unlock grants end and its pending
// unlock requests expire with it, so that a bot created later under the
// same name inherits nothing.
func (s *Store) RevokeClient(ctx context.Context, name, actor string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("token_revoked: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE clients SET disabled = 1 WHERE name = ? AND disabled = 0`, name)
	if err != nil {
		return fmt.Errorf("token_revoked: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	now := ms(s.clock.Now())
	gone, err := deleteReturning(ctx, tx, `DELETE FROM grants WHERE bot = ? RETURNING `+goneCols, []any{name})
	if err != nil {
		return fmt.Errorf("token_revoked: end grants: %w", err)
	}
	requests, err := tx.ExecContext(ctx, `UPDATE unlock_requests SET state = 'expired', decided_at = ? WHERE bot = ? AND state = 'pending'`, now, name)
	if err != nil {
		return fmt.Errorf("token_revoked: end requests: %w", err)
	}
	g := len(gone)
	r, _ := requests.RowsAffected()
	if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: "token_revoked", Bot: name,
		Detail: fmt.Sprintf("grants=%d requests=%d", g, r)}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("token_revoked: %w", err)
	}
	s.notify(endedEvents(gone, GrantRevoked, actor)...)
	return nil
}

func (s *Store) updateClient(ctx context.Context, name, actor, event, detail, q string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", event, err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", event, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: event, Bot: name, Detail: detail}); err != nil {
		return err
	}
	return tx.Commit()
}

// ClientsByPrefix returns the active bots whose token starts with prefix.
func (s *Store) ClientsByPrefix(ctx context.Context, prefix string) ([]Client, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+clientCols+` FROM clients WHERE prefix = ? AND disabled = 0`, prefix)
	if err != nil {
		return nil, fmt.Errorf("find client: %w", err)
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClientActive reports whether a bot of this name exists and is not disabled.
func (s *Store) ClientActive(ctx context.Context, name string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE name = ? AND disabled = 0`, name).Scan(&n); err != nil {
		return false, fmt.Errorf("find client: %w", err)
	}
	return n > 0, nil
}

// ListClients returns all bots by name.
func (s *Store) ListClients(ctx context.Context) ([]Client, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+clientCols+` FROM clients ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list clients: %w", err)
	}
	defer rows.Close()
	var out []Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountActiveClients returns the number of bots that can authenticate.
func (s *Store) CountActiveClients(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE disabled = 0`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count clients: %w", err)
	}
	return n, nil
}

// TouchClient records that a bot used its token.
func (s *Store) TouchClient(ctx context.Context, name string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE clients SET last_used_at = ? WHERE name = ?`, ms(s.clock.Now()), name); err != nil {
		return fmt.Errorf("touch client: %w", err)
	}
	return nil
}
