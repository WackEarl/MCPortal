package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/WackEarl/mcportal/internal/pinhash"
)

// ToolPin is the approved definition of one tool of a server.
type ToolPin struct {
	Server string
	Tool   string
	// Hash identifies Definition (see internal/toolpin).
	Hash string
	// Definition is the canonical JSON of the approved definition.
	Definition []byte
	ApprovedAt time.Time
	ApprovedBy string
}

// ToolPins returns the approved tool definitions of server by tool name.
func (s *Store) ToolPins(ctx context.Context, server string) (map[string]ToolPin, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT tool, hash, definition, approved_at, approved_by FROM tool_pins WHERE server = ?", server)
	if err != nil {
		return nil, fmt.Errorf("list tool pins: %w", err)
	}
	defer rows.Close()
	out := map[string]ToolPin{}
	for rows.Next() {
		p := ToolPin{Server: server}
		var at int64
		if err := rows.Scan(&p.Tool, &p.Hash, &p.Definition, &at, &p.ApprovedBy); err != nil {
			return nil, fmt.Errorf("list tool pins: %w", err)
		}
		// A row whose hash is not the hash of its definition was damaged: the
		// server must not be served on it. "pin revoke" removes it.
		if pinhash.Sum(p.Definition) != p.Hash {
			return nil, fmt.Errorf("list tool pins: the approval of %q does not match its hash; remove it with \"mcportal pin revoke --server %q --tool %q\"", p.Tool, server, p.Tool)
		}
		p.ApprovedAt = fromMS(at)
		out[p.Tool] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list tool pins: %w", err)
	}
	return out, nil
}

// ApproveToolPin stores p as the approved definition of its tool (replacing an
// earlier one) and writes the audit entry "pin_approved" with the old and the
// new hash. The time is the store's clock. previous is the hash that was
// approved before, or "" for a tool that was not.
func (s *Store) ApproveToolPin(ctx context.Context, p ToolPin, previous, actor string) error {
	if pinhash.Sum(p.Definition) != p.Hash {
		return errors.New("approve tool pin: the hash is not the hash of the definition")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("approve tool pin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := s.clock.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO tool_pins (server, tool, hash, definition, approved_at, approved_by)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (server, tool) DO UPDATE SET hash = excluded.hash, definition = excluded.definition,
			approved_at = excluded.approved_at, approved_by = excluded.approved_by`,
		p.Server, p.Tool, p.Hash, p.Definition, ms(now), actor); err != nil {
		return fmt.Errorf("approve tool pin: %w", err)
	}
	detail := "hash=" + p.Hash
	if previous != "" {
		detail += "; replaces=" + previous
	}
	if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "pin_approved", Server: p.Server, Tool: p.Tool, Detail: detail}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("approve tool pin: %w", err)
	}
	return nil
}

// RevokeToolPins removes the approval of one tool of server, or of every tool
// of it if tool is empty, and returns how many it removed. Each removal is
// audited as "pin_revoked". The tools stay as they are on the server; they
// are unapproved again until the operator approves them.
func (s *Store) RevokeToolPins(ctx context.Context, server, tool, actor string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("revoke tool pins: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q, args := "SELECT tool, hash FROM tool_pins WHERE server = ?", []any{server}
	if tool != "" {
		q, args = q+" AND tool = ?", append(args, tool)
	}
	rows, err := tx.QueryContext(ctx, q+" ORDER BY tool", args...)
	if err != nil {
		return 0, fmt.Errorf("revoke tool pins: %w", err)
	}
	var gone []ToolPin
	for rows.Next() {
		p := ToolPin{Server: server}
		if err := rows.Scan(&p.Tool, &p.Hash); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("revoke tool pins: %w", err)
		}
		gone = append(gone, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("revoke tool pins: %w", err)
	}
	_ = rows.Close()
	now := s.clock.Now()
	for _, p := range gone {
		if _, err := tx.ExecContext(ctx, "DELETE FROM tool_pins WHERE server = ? AND tool = ?", server, p.Tool); err != nil {
			return 0, fmt.Errorf("revoke tool pins: %w", err)
		}
		if err := s.audit(ctx, tx, AuditEntry{At: now, Actor: actor, Event: "pin_revoked", Server: server, Tool: p.Tool, Detail: "hash=" + p.Hash}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("revoke tool pins: %w", err)
	}
	return len(gone), nil
}
