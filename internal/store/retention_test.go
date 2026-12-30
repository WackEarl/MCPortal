package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

const day = 24 * time.Hour

// pauseClock is a fake clock whose timers fire at once. onPause sees every one.
type pauseClock struct {
	*clock.Fake
	onPause func(d time.Duration)
}

func (c *pauseClock) NewTimer(d time.Duration) clock.Timer {
	c.onPause(d)
	t := c.Fake.NewTimer(0)
	c.Advance(0)
	return t
}

func countRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// addOldAudit writes n audit entries at the time at.
func addOldAudit(t *testing.T, s *Store, n int, at time.Time) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), `WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < ?)
		INSERT INTO audit (at, actor, event) SELECT ?, 'alpha', 'old' FROM c`, n, ms(at)); err != nil {
		t.Fatal(err)
	}
}

// addRequest writes a request row with exactly these times; a zero decided is
// stored as 0.
func addRequest(t *testing.T, s *Store, id, state string, expires, decided time.Time) {
	t.Helper()
	var decidedMS int64
	if !decided.IsZero() {
		decidedMS = ms(decided)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO unlock_requests (id, code, bot, server, tool, minutes, state, created_at, expires_at, decided_at)
		VALUES (?, 'ABC234', ?, 'mail', 'send', 30, ?, ?, ?, ?)`, id, "bot-"+id, state, ms(expires.Add(-30*time.Minute)), ms(expires), decidedMS); err != nil {
		t.Fatal(err)
	}
}

func requestIDs(t *testing.T, s *Store) []string {
	t.Helper()
	list, err := s.ListRequests(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range list {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

func auditEvents(t *testing.T, s *Store) []AuditEntry {
	t.Helper()
	list, err := s.ListAudit(t.Context(), 100, "")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestAuditRetentionDeletesOldEntriesOnly(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	cutoff := clk.Now().Add(-30 * day)
	for event, at := range map[string]time.Time{
		"ancient": cutoff.Add(-300 * day), "just-older": cutoff.Add(-time.Millisecond),
		"exactly": cutoff, "younger": cutoff.Add(time.Millisecond), "now": clk.Now(),
	} {
		if err := s.Audit(ctx, AuditEntry{At: at, Actor: "alpha", Event: event}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.PruneAudit(ctx, 30)
	if err != nil || p != (Pruned{Audit: 2}) {
		t.Fatalf("PruneAudit(30) = %+v, %v; want 2 audit entries", p, err)
	}
	var events []string
	for _, e := range auditEvents(t, s) {
		events = append(events, e.Event)
		if e.Event == "audit_pruned" && (e.Actor != "mcportal" || e.Detail != "audit=2 requests=0 days=30" || !e.At.Equal(clk.Now())) {
			t.Errorf("audit_pruned = %+v", e)
		}
	}
	slices.Sort(events)
	if want := []string{"audit_pruned", "exactly", "now", "younger"}; !slices.Equal(events, want) {
		t.Errorf("events = %v, want %v", events, want)
	}
	// Nothing left to delete: no further entry.
	if p, err := s.PruneAudit(ctx, 30); err != nil || p != (Pruned{}) {
		t.Errorf("second PruneAudit() = %+v, %v; want nothing", p, err)
	}
	if n := countRows(t, s, "audit"); n != 4 {
		t.Errorf("%d audit entries after a run without work, want 4", n)
	}
}

func TestAuditRetentionKeepsOpenAndValidRequests(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	now := clk.Now()
	old, young := now.Add(-31*day), now.Add(-29*day)
	addRequest(t, s, "old-granted", StateGranted, old, old)
	addRequest(t, s, "old-denied", StateDenied, old, old)
	addRequest(t, s, "old-expired", StateExpired, old, old)
	addRequest(t, s, "young", StateDenied, young, young)
	// Ended late, for example because MCPortal was not running.
	addRequest(t, s, "decided-late", StateExpired, old, young)
	addRequest(t, s, "still-valid", StateGranted, now.Add(time.Minute), old)
	addRequest(t, s, "open", StatePending, now.Add(time.Minute), time.Time{})
	// Open and overdue: the sweeper has to end it first.
	addRequest(t, s, "open-overdue", StatePending, old, time.Time{})
	// An active grant without a request.
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "mail", "send", time.Hour, "cli", "operator"); err != nil {
		t.Fatal(err)
	}

	p, err := s.PruneAudit(ctx, 30)
	if err != nil || p != (Pruned{Requests: 3}) {
		t.Errorf("PruneAudit(30) = %+v, %v; want 3 requests", p, err)
	}
	if got, want := requestIDs(t, s), []string{"decided-late", "open", "open-overdue", "still-valid", "young"}; !slices.Equal(got, want) {
		t.Errorf("requests left = %v, want %v", got, want)
	}
	if e := auditEvents(t, s)[0]; e.Event != "audit_pruned" || e.Detail != "audit=0 requests=3 days=30" {
		t.Errorf("newest audit entry = %+v, want audit_pruned with 3 requests", e)
	}
	if n := countRows(t, s, "grants"); n != 1 {
		t.Errorf("%d grants, want 1", n)
	}
}

func TestAuditRetentionZeroDeletesNothing(t *testing.T) {
	s, clk := openFake(t)
	old := clk.Now().Add(-5000 * day)
	addOldAudit(t, s, 3, old)
	addRequest(t, s, "r1", StateDenied, old, old)
	for _, days := range []int{0, -1} {
		if p, err := s.PruneAudit(t.Context(), days); err != nil || p != (Pruned{}) {
			t.Errorf("PruneAudit(%d) = %+v, %v; want nothing", days, p, err)
		}
	}
	if a, r := countRows(t, s, "audit"), countRows(t, s, "unlock_requests"); a != 3 || r != 1 {
		t.Errorf("%d audit entries and %d requests left, want 3 and 1", a, r)
	}
}

func TestAuditRetentionWorksInBlocks(t *testing.T) {
	for _, table := range []string{"audit", "unlock_requests"} {
		t.Run(table, func(t *testing.T) {
			clk := &pauseClock{Fake: clock.NewFake(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))}
			s, err := Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			old := clk.Now().Add(-400 * day)
			want := Pruned{Audit: 2500}
			if table == "audit" {
				addOldAudit(t, s, 2500, old)
			} else {
				want = Pruned{Requests: 2500}
				if _, err := s.db.ExecContext(t.Context(), `WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 2500)
					INSERT INTO unlock_requests (id, code, bot, server, minutes, state, created_at, expires_at, decided_at)
					SELECT 'r' || i, 'ABC234', 'alpha', 'mail', 30, 'denied', ?1, ?1, ?1 FROM c`, ms(old)); err != nil {
					t.Fatal(err)
				}
			}
			// The rows left at each pause show what every transaction deleted.
			var left []int
			clk.onPause = func(d time.Duration) {
				if d != prunePause {
					t.Errorf("pause of %v, want %v", d, prunePause)
				}
				left = append(left, countRows(t, s, table))
				// Another writer gets the database between two blocks.
				if err := s.RecordDelivery(t.Context(), strconv.Itoa(len(left))); err != nil {
					t.Errorf("write during a pause: %v", err)
				}
			}
			if p, err := s.PruneAudit(t.Context(), 365); err != nil || p != want {
				t.Errorf("PruneAudit() = %+v, %v; want %+v", p, err, want)
			}
			if want := []int{1500, 500}; !slices.Equal(left, want) {
				t.Errorf("rows left at the pauses = %v, want %v (3 blocks)", left, want)
			}
		})
	}
}

func TestAuditRetentionEndsWithContextAndRecordsWhatIsGone(t *testing.T) {
	s, clk := openFake(t)
	addOldAudit(t, s, 2500, clk.Now().Add(-400*day))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		p   Pruned
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := s.PruneAudit(ctx, 365)
		done <- result{p, err}
	}()
	if !clk.WaitForTimers(1, 5*time.Second) {
		t.Fatal("no pause after the first block")
	}
	cancel()
	select {
	case r := <-done:
		if !errors.Is(r.err, context.Canceled) || r.p != (Pruned{Audit: 1000}) {
			t.Errorf("PruneAudit() = %+v, %v; want 1000 entries and context.Canceled", r.p, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PruneAudit did not end with its context")
	}
	if e := auditEvents(t, s)[0]; e.Event != "audit_pruned" || e.Detail != "audit=1000 requests=0 days=365" {
		t.Errorf("newest audit entry = %+v, want audit_pruned with 1000 entries", e)
	}
}
