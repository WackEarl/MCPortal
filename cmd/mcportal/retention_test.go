package main

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/store"
)

// serve deletes entries that are older than the retention, by default 365 days,
// and with MCPORTAL_AUDIT_RETENTION_DAYS=0 none.
func TestServeAuditRetention(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		kept bool // the entry that is 400 days old
	}{
		{"default", nil, false},
		{"off", []string{"MCPORTAL_AUDIT_RETENTION_DAYS=0"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.WithoutCancel(t.Context())
			db, err := store.Open(ctx, testData(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			now := time.Now()
			for event, days := range map[string]int{"older": 400, "younger": 300} {
				if err := db.Audit(ctx, store.AuditEntry{At: now.AddDate(0, 0, -days), Actor: "test", Event: event}); err != nil {
					t.Fatal(err)
				}
			}
			// An overdue request shows when the sweeper has run: it ends this
			// request first.
			if _, _, err := db.CreateRequest(ctx, store.UnlockRequest{ID: "r1", Code: "ABC234", Bot: "alpha", Server: "mail", Tool: "send", Minutes: 5, ExpiresAt: now.Add(-time.Minute)}); err != nil {
				t.Fatal(err)
			}
			cmd, _, _ := startServe(t, writeConfig(t, `{"mcpServers": {}}`), tc.env...)
			waitForEvent := func(event string) {
				t.Helper()
				for deadline := time.Now().Add(30 * time.Second); !slices.Contains(auditEventNames(t, db), event); time.Sleep(50 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("no audit entry %q", event)
					}
				}
			}
			waitForEvent("expired")
			if !tc.kept {
				waitForEvent("audit_pruned")
			}
			// serve waits for a running deletion before it exits.
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("serve ended with %v", err)
			}
			events := auditEventNames(t, db)
			if got := slices.Contains(events, "older"); got != tc.kept {
				t.Errorf("entry of 400 days kept = %v, want %v", got, tc.kept)
			}
			if got := slices.Contains(events, "audit_pruned"); got == tc.kept {
				t.Errorf("audit_pruned written = %v, want %v", got, !tc.kept)
			}
			if !slices.Contains(events, "younger") {
				t.Error("the entry of 300 days is gone")
			}
		})
	}
}

func auditEventNames(t *testing.T, db *store.Store) []string {
	t.Helper()
	list, err := db.ListAudit(t.Context(), 100, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Event)
	}
	return names
}
