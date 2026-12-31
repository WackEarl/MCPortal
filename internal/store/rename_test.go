package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// dumpState is every row of the tables that a rename must not touch when it
// is refused, as text.
func dumpState(t *testing.T, s *Store) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"clients", "grants", "unlock_requests", "audit", "access_state"} {
		rows, err := s.db.QueryContext(t.Context(), "SELECT * FROM "+table+" ORDER BY rowid")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "%s %v\n", table, vals)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return b.String()
}

// renameFixture has the active bots alpha (with a grant, an open request, a
// denied request and a recorded access) and gamma, and the revoked bot old.
func renameFixture(t *testing.T) (*Store, *clock.Fake) {
	t.Helper()
	s, clk := openFake(t)
	ctx := t.Context()
	for _, bot := range []string{"alpha", "gamma", "old"} {
		if err := s.CreateClient(ctx, bot, "hash-"+bot, "mcp_"+bot, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeClient(ctx, "old", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g-alpha", "alpha", "mail", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRequest(ctx, newReq("r-open", "alpha", "files", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateRequest(ctx, newReq("r-denied", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r-denied", Via: "cli", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAccess(ctx, "alpha", "fp", "summary"); err != nil {
		t.Fatal(err)
	}
	return s, clk
}

func TestRenameClientMovesTheBot(t *testing.T) {
	s, _ := renameFixture(t)
	ctx := t.Context()
	before, _ := s.ListClients(ctx)
	var alpha Client
	for _, c := range before {
		if c.Name == "alpha" {
			alpha = c
		}
	}
	res, err := s.RenameClient(ctx, "alpha", "beta", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if res.Grants != 1 || res.Requests != 1 {
		t.Errorf("RenameClient() = %+v, want 1 grant and 1 request", res)
	}
	after, _ := s.ListClients(ctx)
	var beta Client
	for _, c := range after {
		if c.Name == "alpha" {
			t.Errorf("alpha still exists: %+v", c)
		}
		if c.Name == "beta" {
			beta = c
		}
	}
	alpha.Name = "beta"
	if beta != alpha {
		t.Errorf("renamed client = %+v, want %+v: only the name may change", beta, alpha)
	}
	if found, err := s.ClientsByPrefix(ctx, "mcp_alpha"); err != nil || len(found) != 1 || found[0].Name != "beta" || found[0].TokenHash != "hash-alpha" {
		t.Errorf("ClientsByPrefix(token prefix) = %+v, %v; want the token to find beta", found, err)
	}
	if _, ok, _ := windowUntil(ctx, s, "beta", "mail", "send"); !ok {
		t.Error("the window grant did not move to beta")
	}
	if _, ok, _ := windowUntil(ctx, s, "alpha", "mail", "send"); ok {
		t.Error("alpha keeps a window grant")
	}
	if r, err := s.GetRequest(ctx, "r-open"); err != nil || r.State != StateExpired || r.Bot != "alpha" {
		t.Errorf("open request = %+v, %v; want it expired and still alpha's", r, err)
	}
	if r, err := s.GetRequest(ctx, "r-denied"); err != nil || r.State != StateDenied || r.Bot != "alpha" {
		t.Errorf("finished request = %+v, %v; want it unchanged under alpha", r, err)
	}
	states, _ := s.AccessStates(ctx)
	if _, ok := states["alpha"]; ok || states["beta"].Fingerprint != "fp" {
		t.Errorf("access states = %+v, want the record under beta only", states)
	}

	onBeta, _ := s.ListAudit(ctx, 10, "beta")
	if len(onBeta) != 1 || onBeta[0].Event != "token_renamed" || onBeta[0].Actor != "cli" || onBeta[0].Detail != "from=alpha" {
		t.Errorf("audit of beta = %+v, want one token_renamed from=alpha", onBeta)
	}
	var sawOld bool
	onAlpha, _ := s.ListAudit(ctx, 20, "alpha")
	for _, e := range onAlpha {
		if e.Event == "token_renamed" {
			sawOld = true
			if e.Detail != "to=beta grants=1 requests=1" || e.Actor != "cli" {
				t.Errorf("token_renamed of alpha = %+v", e)
			}
		}
	}
	if !sawOld {
		t.Error("no token_renamed entry under alpha")
	}
}

func TestRenameClientRefusalChangesNothing(t *testing.T) {
	cases := []struct {
		name, from, to string
		want           error
	}{
		{"new name is an active bot", "alpha", "gamma", ErrExists},
		{"new name is a revoked bot", "alpha", "old", ErrExists},
		{"old is missing", "nobody", "beta", ErrNotFound},
		{"old is revoked", "old", "beta", ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := renameFixture(t)
			// A stray row under the new name must survive a refusal too.
			if _, err := s.GrantWindow(t.Context(), "g-stray", tc.to, "mail", "send", time.Hour, "cli", "op"); err != nil {
				t.Fatal(err)
			}
			before := dumpState(t, s)
			if _, err := s.RenameClient(t.Context(), tc.from, tc.to, "cli"); !errors.Is(err, tc.want) {
				t.Fatalf("RenameClient(%s, %s) = %v, want %v", tc.from, tc.to, err, tc.want)
			}
			if after := dumpState(t, s); after != before {
				t.Errorf("a refused rename changed the state:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// A rename to a name that has stray rows (no bot owns them) must not pass
// them on; and neither must a later token create.
func TestRenameAndCreateEndStrayRowsOfTheName(t *testing.T) {
	s, clk := renameFixture(t)
	ctx := t.Context()
	for _, bot := range []string{"beta", "ghost"} {
		if _, err := s.GrantWindow(ctx, "g-"+bot, bot, "mail", "send", time.Hour, "cli", "op"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.CreateRequest(ctx, newReq("r-"+bot, bot, "files", 30, clk.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RenameClient(ctx, "alpha", "beta", "cli"); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRequest(ctx, "r-beta"); err != nil || r.State == StatePending {
		t.Errorf("stray request of the new name = %+v, %v; want it ended", r, err)
	}
	grants, _ := s.ListGrants(ctx)
	var n int
	for _, g := range grants {
		if g.Bot == "beta" {
			n++
			if g.ID == "g-beta" {
				t.Error("stray grant of the new name survived")
			}
		}
	}
	if n != 1 {
		t.Errorf("beta has %d grants, want only alpha's", n)
	}

	if err := s.CreateClient(ctx, "ghost", "hash-ghost", "mcp_ghost", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := windowUntil(ctx, s, "ghost", "mail", "send"); ok {
		t.Error("token create passed a stray grant on to the new bot")
	}
	if r, err := s.GetRequest(ctx, "r-ghost"); err != nil || r.State == StatePending {
		t.Errorf("stray request = %+v, %v; want it ended by token create", r, err)
	}
}

// Requests of the bot during a rename see it either before or after, never
// half done.
func TestRenameClientIsAtomicUnderLoad(t *testing.T) {
	s, _ := renameFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for ctx.Err() == nil {
				a, _, _ := windowUntil(ctx, s, "alpha", "mail", "send")
				_ = a
				clients, err := s.ClientsByPrefix(ctx, "mcp_alpha")
				if err == nil && len(clients) != 1 && ctx.Err() == nil {
					t.Errorf("the token found %d bots during the rename", len(clients))
					return
				}
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := s.RenameClient(t.Context(), "alpha", "beta", "cli"); err != nil {
		t.Error(err)
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	wg.Wait()
	if _, ok, _ := windowUntil(t.Context(), s, "beta", "mail", "send"); !ok {
		t.Error("the grant is not beta's after the rename")
	}
}

func TestChangeAccessWritesAuditAndState(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if err := s.CreateClient(ctx, "alpha", "h", "p", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAccess(ctx, "alpha", "fp1", "s1"); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.ListAudit(ctx, 10, "alpha"); len(a) != 1 { // token_created only
		t.Errorf("RecordAccess wrote an audit entry: %+v", a)
	}
	if err := s.ChangeAccess(ctx, "alpha", "fp2", "s2", "role dev -> ops"); err != nil {
		t.Fatal(err)
	}
	states, _ := s.AccessStates(ctx)
	if got := states["alpha"]; got.Fingerprint != "fp2" || got.Summary != "s2" {
		t.Errorf("state = %+v, want fp2/s2", got)
	}
	a, _ := s.ListAudit(ctx, 10, "alpha")
	if len(a) != 2 || a[0].Event != "access_changed" || a[0].Actor != "config" || a[0].Detail != "role dev -> ops" {
		t.Errorf("audit = %+v, want access_changed by config on top", a)
	}
}

// If the audit entry cannot be written the record stays old, so that the next
// check writes the entry.
func TestChangeAccessKeepsTheOldStateIfTheAuditFails(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if err := s.RecordAccess(ctx, "alpha", "fp1", "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER no_access_audit BEFORE INSERT ON audit WHEN NEW.event = 'access_changed'
		BEGIN SELECT RAISE(ABORT, 'audit is broken'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeAccess(ctx, "alpha", "fp2", "s2", "x"); err == nil {
		t.Fatal("ChangeAccess with a broken audit succeeded")
	}
	if got, _ := s.AccessStates(ctx); got["alpha"].Fingerprint != "fp1" {
		t.Errorf("state = %+v, want the old record kept", got["alpha"])
	}
}

func TestPruneAccessStatesKeepsActiveBots(t *testing.T) {
	s, _ := renameFixture(t)
	ctx := t.Context()
	for _, bot := range []string{"gamma", "old", "never"} {
		if err := s.RecordAccess(ctx, bot, "fp", "s"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PruneAccessStates(ctx); err != nil {
		t.Fatal(err)
	}
	states, _ := s.AccessStates(ctx)
	if len(states) != 2 || states["alpha"].Bot == "" || states["gamma"].Bot == "" {
		t.Errorf("states after prune = %+v, want alpha and gamma only", states)
	}
}
