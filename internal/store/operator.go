package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Operator is the account of the password page.
type Operator struct {
	PasswordHash string
	TOTPSecret   string // encrypted; empty means TOTP is off
	TOTPLastStep int64
	ChangedAt    time.Time
}

// GetOperator returns the operator, or ErrNotFound if no password is set.
func (s *Store) GetOperator(ctx context.Context) (Operator, error) {
	var o Operator
	var changed int64
	err := s.db.QueryRowContext(ctx, `SELECT password_hash, totp_secret, totp_last_step, changed_at FROM operator WHERE id = 1`).
		Scan(&o.PasswordHash, &o.TOTPSecret, &o.TOTPLastStep, &changed)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNotFound
	}
	if err != nil {
		return o, fmt.Errorf("read operator: %w", err)
	}
	o.ChangedAt = fromMS(changed)
	return o, nil
}

// SetPassword sets the operator password and ends all sessions.
func (s *Store) SetPassword(ctx context.Context, hash, actor string) error {
	return s.changeOperator(ctx, actor, "password_changed",
		`INSERT INTO operator (id, password_hash, changed_at) VALUES (1, ?, ?)
		ON CONFLICT (id) DO UPDATE SET password_hash = excluded.password_hash, changed_at = excluded.changed_at`,
		hash, ms(s.clock.Now()))
}

// InitPassword sets the operator password only if there is none yet and
// reports whether it did. An existing password (and its TOTP secret and
// sessions) stays untouched, so that it can run at every start.
func (s *Store) InitPassword(ctx context.Context, hash, actor string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("init operator: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO operator (id, password_hash, changed_at) VALUES (1, ?, ?)
		ON CONFLICT (id) DO NOTHING`, hash, ms(s.clock.Now()))
	if err != nil {
		return false, fmt.Errorf("init operator: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: "password_changed", Detail: "provisioned from a file"}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SetTOTP sets (or with an empty secret removes) the encrypted TOTP secret
// and ends all sessions. lastStep is the step of the confirmation code, so
// that it cannot be used again for a login.
func (s *Store) SetTOTP(ctx context.Context, sealed string, lastStep int64, actor string) error {
	event := "totp_enabled"
	if sealed == "" {
		event = "totp_disabled"
	}
	return s.changeOperator(ctx, actor, event,
		`UPDATE operator SET totp_secret = ?, totp_last_step = ?, changed_at = ? WHERE id = 1`, sealed, lastStep, ms(s.clock.Now()))
}

func (s *Store) changeOperator(ctx context.Context, actor, event, q string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("change operator: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("change operator: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("end sessions: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{Actor: actor, Event: event}); err != nil {
		return err
	}
	return tx.Commit()
}

// UseTOTPStep records a used TOTP time step. It returns false if this or a
// later step was used before, so that every code works only once.
func (s *Store) UseTOTPStep(ctx context.Context, step int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE operator SET totp_last_step = ? WHERE id = 1 AND totp_last_step < ?`, step, step)
	if err != nil {
		return false, fmt.Errorf("record TOTP step: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Session is a login session of the password page.
type Session struct {
	TokenHash  string
	CSRF       string
	CreatedAt  time.Time
	LastSeenAt time.Time
	AuthAt     time.Time
}

// CreateSession stores a new session.
func (s *Store) CreateSession(ctx context.Context, tokenHash, csrf string) (Session, error) {
	now := s.clock.Now()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, csrf, created_at, last_seen_at, auth_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, csrf, ms(now), ms(now), ms(now)); err != nil {
		return Session{}, fmt.Errorf("create session: %w", err)
	}
	return Session{TokenHash: tokenHash, CSRF: csrf, CreatedAt: now, LastSeenAt: now, AuthAt: now}, nil
}

// GetSession returns a session by token hash.
func (s *Store) GetSession(ctx context.Context, tokenHash string) (Session, error) {
	se := Session{TokenHash: tokenHash}
	var created, seen, authAt int64
	err := s.db.QueryRowContext(ctx, `SELECT csrf, created_at, last_seen_at, auth_at FROM sessions WHERE token_hash = ?`, tokenHash).
		Scan(&se.CSRF, &created, &seen, &authAt)
	if errors.Is(err, sql.ErrNoRows) {
		return se, ErrNotFound
	}
	if err != nil {
		return se, fmt.Errorf("read session: %w", err)
	}
	se.CreatedAt, se.LastSeenAt, se.AuthAt = fromMS(created), fromMS(seen), fromMS(authAt)
	return se, nil
}

// TouchSession records activity; reauth also renews the login time.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, reauth bool) error {
	now := ms(s.clock.Now())
	q := `UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`
	args := []any{now, tokenHash}
	if reauth {
		q = `UPDATE sessions SET last_seen_at = ?, auth_at = ? WHERE token_hash = ?`
		args = []any{now, now, tokenHash}
	}
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	return nil
}

// DeleteSession ends one session.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// SweepSessions deletes sessions idle since idleBefore or created before
// createdBefore.
func (s *Store) SweepSessions(ctx context.Context, idleBefore, createdBefore time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE last_seen_at <= ? OR created_at <= ?`,
		ms(idleBefore), ms(createdBefore)); err != nil {
		return fmt.Errorf("sweep sessions: %w", err)
	}
	return nil
}
