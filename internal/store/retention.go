package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// pruneBlock is the most rows that PruneAudit deletes in one transaction,
	// so that no other writer waits long for the database.
	pruneBlock = 1000
	// prunePause is the time between two blocks, in which others can write.
	prunePause = 100 * time.Millisecond
)

// Pruned counts what PruneAudit deleted.
type Pruned struct {
	Audit    int // audit entries
	Requests int // unlock requests
}

// PruneAudit deletes the audit entries that are older than days and the unlock
// requests that are over (granted, denied or expired) and whose validity and
// decision are both older than that. Open requests and grants are never
// touched. days <= 0 deletes nothing.
//
// It deletes in blocks with a pause after each full one and may take long, so
// it must not run in the sweeper itself. A run that deleted something writes
// one audit entry, also when it ends early by an error or by ctx; the returned
// counts are right in that case too.
func (s *Store) PruneAudit(ctx context.Context, days int) (Pruned, error) {
	var p Pruned
	if days <= 0 {
		return p, nil
	}
	cutoff := ms(s.clock.Now().Add(-time.Duration(days) * 24 * time.Hour))
	var err error
	p.Audit, err = s.pruneBlocks(ctx, `DELETE FROM audit WHERE id IN (
		SELECT id FROM audit WHERE at < ? ORDER BY at LIMIT ?)`, cutoff, pruneBlock)
	if err == nil {
		// The states are named instead of state != 'pending' so that the
		// index on (state, expires_at) is used.
		p.Requests, err = s.pruneBlocks(ctx, `DELETE FROM unlock_requests WHERE id IN (
			SELECT id FROM unlock_requests WHERE state IN ('granted', 'denied', 'expired') AND expires_at < ? AND decided_at < ? LIMIT ?)`,
			cutoff, cutoff, pruneBlock)
	}
	if err != nil {
		err = fmt.Errorf("prune audit: %w", err)
	}
	if p != (Pruned{}) {
		// What is gone is recorded, also when ctx ended the run.
		err = errors.Join(err, s.Audit(context.WithoutCancel(ctx), AuditEntry{Actor: "mcportal", Event: "audit_pruned",
			Detail: fmt.Sprintf("audit=%d requests=%d days=%d", p.Audit, p.Requests, days)}))
	}
	return p, err
}

// pruneBlocks runs the DELETE q, which deletes at most pruneBlock rows, until
// nothing is left for it, and returns how many rows it deleted.
func (s *Store) pruneBlocks(ctx context.Context, q string, args ...any) (int, error) {
	total := 0
	for {
		res, err := s.db.ExecContext(ctx, q, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(n)
		if n < pruneBlock {
			return total, nil
		}
		if err := s.pause(ctx, prunePause); err != nil {
			return total, err
		}
	}
}

// pause waits for d or until ctx is done.
func (s *Store) pause(ctx context.Context, d time.Duration) error {
	t := s.clock.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C():
		return nil
	}
}
