package unlock

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// retentionInterval is the least time between the starts of two retention
// sweeps.
const retentionInterval = time.Hour

// retention is the state of the retention sweep. last is only used by tick.
type retention struct {
	last    time.Time // start of the last run; zero before the first
	running atomic.Bool
}

// pruneAsync deletes old audit entries and unlock requests
// (AuditRetentionDays) in a goroutine added to wg: at most once per
// retentionInterval and never twice at the same time. The sweeper does not wait
// for it, because it pauses between its blocks. It ends with ctx.
func (s *Service) pruneAsync(ctx context.Context, wg *sync.WaitGroup) {
	days := s.opts.AuditRetentionDays
	if days <= 0 || s.retention.running.Load() {
		return
	}
	now := s.opts.Clock.Now()
	if !s.retention.last.IsZero() && now.Sub(s.retention.last) < retentionInterval {
		return
	}
	s.retention.last = now
	s.retention.running.Store(true)
	wg.Go(func() {
		defer s.retention.running.Store(false)
		p, err := s.opts.Store.PruneAudit(ctx, days)
		if p.Audit > 0 || p.Requests > 0 {
			s.log.Info("old audit entries and unlock requests deleted", "audit", p.Audit, "requests", p.Requests, "retentionDays", days)
		}
		if err != nil && ctx.Err() == nil {
			s.log.Error("deleting old audit entries and unlock requests failed", "error", err.Error())
		}
	})
}
