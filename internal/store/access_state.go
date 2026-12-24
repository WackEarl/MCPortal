package store

import (
	"context"
	"fmt"
)

// AccessState is the access of one bot as MCPortal last recorded it: the
// canonical summary (names and hashes only) and its fingerprint.
type AccessState struct {
	Bot         string
	Fingerprint string
	Summary     string
}

// AccessStates returns the recorded access of every bot, by bot name.
func (s *Store) AccessStates(ctx context.Context) (map[string]AccessState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT bot, fingerprint, summary FROM access_state`)
	if err != nil {
		return nil, fmt.Errorf("list access state: %w", err)
	}
	defer rows.Close()
	out := map[string]AccessState{}
	for rows.Next() {
		var a AccessState
		if err := rows.Scan(&a.Bot, &a.Fingerprint, &a.Summary); err != nil {
			return nil, fmt.Errorf("list access state: %w", err)
		}
		out[a.Bot] = a
	}
	return out, rows.Err()
}

const upsertAccessState = `INSERT INTO access_state (bot, fingerprint, summary, updated_at) VALUES (?, ?, ?, ?)
	ON CONFLICT (bot) DO UPDATE SET fingerprint = excluded.fingerprint, summary = excluded.summary, updated_at = excluded.updated_at`

// RecordAccess records the starting point of a bot: no audit entry.
func (s *Store) RecordAccess(ctx context.Context, bot, fingerprint, summary string) error {
	if _, err := s.db.ExecContext(ctx, upsertAccessState, bot, fingerprint, summary, ms(s.clock.Now())); err != nil {
		return fmt.Errorf("record access: %w", err)
	}
	return nil
}

// ChangeAccess records a new access of a bot and writes the audit entry
// access_changed (actor config) with detail, in one transaction: if the entry
// cannot be written the old record stays and the next check writes it.
func (s *Store) ChangeAccess(ctx context.Context, bot, fingerprint, summary, detail string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("change access: %w", err)
	}
	defer tx.Rollback()
	now := s.clock.Now()
	if _, err := tx.ExecContext(ctx, upsertAccessState, bot, fingerprint, summary, ms(now)); err != nil {
		return fmt.Errorf("change access: %w", err)
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: "config", Event: "access_changed", Bot: bot, Detail: detail}); err != nil {
		return err
	}
	return tx.Commit()
}

// PruneAccessStates deletes the records of bots that are not active (revoked,
// or never existed), so that a bot created later under the name starts new.
func (s *Store) PruneAccessStates(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM access_state WHERE bot NOT IN (SELECT name FROM clients WHERE disabled = 0)`); err != nil {
		return fmt.Errorf("prune access state: %w", err)
	}
	return nil
}
