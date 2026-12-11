package store

import (
	"context"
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
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "token_created", Bot: name, Detail: "prefix=" + prefix}); err != nil {
		return err
	}
	return tx.Commit()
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
	gone, err := deleteReturning(ctx, tx, `DELETE FROM grants WHERE bot = ? RETURNING kind, bot, server, tool, via, request_id`, []any{name}, actor)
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
	s.notify(gone...)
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
