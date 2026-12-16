package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/hub"
	"github.com/WackEarl/mcportal/internal/store"
)

// Limits of the reports about secrets.
const (
	// secretReportEvery is how often the same bot, server, tool and direction
	// get an audit entry and an event. A bot that sends a secret in a loop
	// would otherwise fill the audit log; what is held back is counted in the
	// next entry.
	secretReportEvery = time.Minute
	// secretAuditBudget bounds the write of an audit entry.
	secretAuditBudget = 3 * time.Second
	// maxAuditFindings is how many positions an audit entry lists.
	maxAuditFindings = 10
	// maxEventFindings is how many positions an event lists.
	maxEventFindings = 20
	// maxSecretKeys bounds the memory of the throttle.
	maxSecretKeys = 4096
)

// Audit events of the secret detection: the secret was passed on, or it was
// not.
const (
	auditSecretWarned  = "secret_warned"
	auditSecretBlocked = "secret_blocked"
)

type secretKey struct{ bot, server, tool, direction, action string }

type secretSlot struct {
	at         time.Time
	suppressed int
}

// secretWatch is hub.Options.OnSecret: it counts a finding, and writes the
// audit entry and the event for it (not more than one per secretReportEvery
// for the same bot, server, tool and direction). The hub logs the finding
// itself and refuses or passes the call whatever happens here, so a failing
// audit write is logged and nothing more.
type secretWatch struct {
	log   *slog.Logger
	audit func(ctx context.Context, e store.AuditEntry) error
	emit  func(typ string, data map[string]any)
	// count is told about every finding (server, direction, action); may be nil.
	count func(server, direction, action string)
	now   func() time.Time

	mu   sync.Mutex
	last map[secretKey]*secretSlot
}

func newSecretWatch(log *slog.Logger, audit func(context.Context, store.AuditEntry) error, emit func(string, map[string]any)) *secretWatch {
	return &secretWatch{log: log, audit: audit, emit: emit, now: time.Now, last: map[secretKey]*secretSlot{}}
}

func (w *secretWatch) onSecret(ctx context.Context, ev hub.SecretEvent) {
	action := "warn"
	if ev.Block {
		action = "block"
	}
	if w.count != nil {
		w.count(ev.Server, ev.Direction, action)
	}
	suppressed, ok := w.take(secretKey{ev.Bot, ev.Server, ev.Tool, ev.Direction, action})
	if !ok {
		return
	}
	n := min(len(ev.Findings), maxEventFindings)
	list := make([]map[string]any, 0, n)
	for _, f := range ev.Findings[:n] {
		list = append(list, map[string]any{"kind": f.Kind, "path": f.Path, "offset": f.Offset})
	}
	w.emit(events.SecretDetected, map[string]any{
		"bot": ev.Bot, "server": ev.Server, "tool": ev.Tool, "direction": ev.Direction, "action": action,
		"count": ev.Count, "findings": list, "suppressed": suppressed,
	})
	name := auditSecretWarned
	if ev.Block {
		name = auditSecretBlocked
	}
	// The write is short, and the finding is worth keeping if the request ends.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), secretAuditBudget)
	defer cancel()
	if err := w.audit(wctx, store.AuditEntry{
		Actor: ev.Bot, Event: name, Bot: ev.Bot, Server: ev.Server, Tool: ev.Tool, Detail: secretDetail(ev, suppressed),
	}); err != nil {
		w.log.Error("writing the audit log failed", "event", name, "error", err.Error())
	}
}

// take decides whether this finding gets an audit entry and an event. It
// returns how many findings of the same kind of call were held back since the
// last one.
func (w *secretWatch) take(k secretKey) (suppressed int, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	slot := w.last[k]
	if slot != nil && now.Sub(slot.at) < secretReportEvery {
		slot.suppressed++
		return 0, false
	}
	if slot == nil {
		if len(w.last) >= maxSecretKeys {
			for key, s := range w.last {
				if now.Sub(s.at) >= secretReportEvery {
					delete(w.last, key)
				}
			}
			if len(w.last) >= maxSecretKeys {
				// Full of recent entries: report without remembering.
				return 0, true
			}
		}
		slot = &secretSlot{}
		w.last[k] = slot
	}
	suppressed, slot.at, slot.suppressed = slot.suppressed, now, 0
	return suppressed, true
}

// secretDetail is the audit text: direction, action, how many findings and the
// first positions as kind@path:offset. Never a value.
func secretDetail(ev hub.SecretEvent, suppressed int) string {
	action := "warn"
	if ev.Block {
		action = "block"
	}
	n := min(len(ev.Findings), maxAuditFindings)
	parts := make([]string, 0, n)
	for _, f := range ev.Findings[:n] {
		parts = append(parts, f.String())
	}
	d := fmt.Sprintf("direction=%s action=%s findings=%d at=%s", ev.Direction, action, ev.Count, strings.Join(parts, ","))
	if suppressed > 0 {
		d += fmt.Sprintf(" held_back=%d", suppressed)
	}
	return d
}
