package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// accessAuditTimeout bounds one check, so that a slow database cannot hold up
// a reload.
const accessAuditTimeout = 10 * time.Second

// accessLedger is the part of the store that the access audit uses.
type accessLedger interface {
	ListClients(ctx context.Context) ([]store.Client, error)
	AccessStates(ctx context.Context) (map[string]store.AccessState, error)
	RecordAccess(ctx context.Context, bot, fingerprint, summary string) error
	ChangeAccess(ctx context.Context, bot, fingerprint, summary, detail string) error
	PruneAccessStates(ctx context.Context) error
}

// reconcileAccess writes the audit entry access_changed (actor config) for
// every active bot whose access, as the config gives it now, differs from
// what was recorded, and records the new state (SPEC 12.3c). A bot that has no
// record yet only gets its starting point, without an entry: otherwise the
// first start would report every bot. The entry names roles, servers, tool
// filters and label keys, never a value. The rights are already in force when
// this runs: a failure is logged and leaves the record as it was, so the next
// check writes the entry.
func reconcileAccess(ctx context.Context, log *slog.Logger, cfg *config.Config, db accessLedger) {
	ctx, cancel := context.WithTimeout(ctx, accessAuditTimeout)
	defer cancel()
	clients, err := db.ListClients(ctx)
	if err != nil {
		log.Error("access audit: listing the bots failed", "error", err.Error())
		return
	}
	states, err := db.AccessStates(ctx)
	if err != nil {
		log.Error("access audit: reading the recorded access failed", "error", err.Error())
		return
	}
	servers := cfg.Names()
	for _, c := range clients {
		if c.Disabled {
			continue
		}
		sum := cfg.Access.Summary(c.Name, servers)
		canon, fingerprint := sum.Encode()
		prev, known := states[c.Name]
		switch {
		case !known:
			if err := db.RecordAccess(ctx, c.Name, fingerprint, canon); err != nil {
				log.Error("access audit: recording the access failed", "bot", c.Name, "error", err.Error())
			}
		case prev.Fingerprint != fingerprint:
			detail := "access changed"
			if old, err := config.DecodeAccessSummary(prev.Summary); err == nil {
				if d := sum.Diff(old); d != "" {
					detail = d
				}
			}
			if err := db.ChangeAccess(ctx, c.Name, fingerprint, canon, detail); err != nil {
				log.Error("access audit: writing the entry failed, it is retried at the next check", "bot", c.Name, "error", err.Error())
			}
		}
	}
	if err := db.PruneAccessStates(ctx); err != nil {
		log.Error("access audit: removing the records of revoked bots failed", "error", err.Error())
	}
}
