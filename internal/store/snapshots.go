package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Snapshot is the stored tools/list result of a server.
type Snapshot struct {
	Server    string
	StartHash string
	// Tools is the JSON encoding of the tool list.
	Tools     []byte
	UpdatedAt time.Time
}

// SaveSnapshot stores (replaces) the snapshot of a server.
func (s *Store) SaveSnapshot(ctx context.Context, snap Snapshot) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO tool_snapshots (server, start_hash, tools, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT (server) DO UPDATE SET start_hash = excluded.start_hash, tools = excluded.tools, updated_at = excluded.updated_at`,
		snap.Server, snap.StartHash, snap.Tools, snap.UpdatedAt.Unix())
	if err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	return nil
}

// LoadSnapshot returns the snapshot of server if it was taken with the same
// start parameters, otherwise ErrNotFound.
func (s *Store) LoadSnapshot(ctx context.Context, server, startHash string) (Snapshot, error) {
	snap := Snapshot{Server: server}
	var updated int64
	err := s.db.QueryRowContext(ctx, "SELECT start_hash, tools, updated_at FROM tool_snapshots WHERE server = ?", server).
		Scan(&snap.StartHash, &snap.Tools, &updated)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && snap.StartHash != startHash) {
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("load snapshot: %w", err)
	}
	snap.UpdatedAt = time.Unix(updated, 0)
	return snap, nil
}
