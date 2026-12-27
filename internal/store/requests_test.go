package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRequestByRunAndList(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if _, _, err := s.CreateRequest(ctx, newReq("r2", "beta", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRun(ctx, "r1", "run-1", "https://approval.example/run-1"); err != nil {
		t.Fatal(err)
	}

	got, err := s.RequestByRun(ctx, "run-1")
	if err != nil || got.ID != "r1" || got.RunID != "run-1" || got.ApprovalURL != "https://approval.example/run-1" {
		t.Errorf("RequestByRun(run-1) = %+v, %v; want r1 with its run", got, err)
	}
	if _, err := s.RequestByRun(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RequestByRun(unknown) = %v, want ErrNotFound", err)
	}

	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: false, Via: "cli", Actor: "cli"}); err != nil {
		t.Fatal(err)
	}
	ids := func(pendingOnly bool) []string {
		t.Helper()
		rs, err := s.ListRequests(ctx, pendingOnly)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(false); !slices.Equal(got, []string{"r2", "r1"}) {
		t.Errorf("ListRequests(all) = %v, want newest first [r2 r1]", got)
	}
	if got := ids(true); !slices.Equal(got, []string{"r2"}) {
		t.Errorf("ListRequests(pending only) = %v, want [r2]", got)
	}
}

func TestEndRequestAndCancelDone(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.EndRequest(ctx, "r1", "approk", "expired at approk"); err != nil {
		t.Fatal(err)
	}
	r, err := s.GetRequest(ctx, "r1")
	if err != nil || r.State != StateExpired || r.DecidedVia != "approk" {
		t.Errorf("request after EndRequest = %+v, %v; want expired via approk", r, err)
	}
	if err := s.EndRequest(ctx, "r1", "approk", ""); !errors.Is(err, ErrNotPending) {
		t.Errorf("EndRequest(already ended) = %v, want ErrNotPending", err)
	}
	if err := s.EndRequest(ctx, "unknown", "approk", ""); !errors.Is(err, ErrNotPending) {
		t.Errorf("EndRequest(unknown) = %v, want ErrNotPending", err)
	}
	entries, _ := s.ListAudit(ctx, 1, "alpha")
	if len(entries) != 1 || entries[0].Event != "expired" || entries[0].Detail != "expired at approk" {
		t.Errorf("newest audit entry = %+v, want the expiry with its detail", entries)
	}

	// MarkCancelDone takes the request out of ListCancelable.
	if err := s.SetRun(ctx, "r1", "run-1", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ListCancelable(ctx, 10); err != nil || len(got) != 0 {
		// Decided via "approk": the approval service ended it itself.
		t.Fatalf("ListCancelable() = %v, %v; want none for a request ended by approk", got, err)
	}
	if _, _, err := s.CreateRequest(ctx, newReq("r2", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRun(ctx, "r2", "run-2", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.EndRequest(ctx, "r2", "mcportal", "expired"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListCancelable(ctx, 10); len(got) != 1 || got[0].ID != "r2" {
		t.Fatalf("ListCancelable() = %v, want r2", got)
	}
	if err := s.MarkCancelDone(ctx, "r2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ListCancelable(ctx, 10); len(got) != 0 {
		t.Errorf("ListCancelable() after MarkCancelDone = %v, want none", got)
	}
}

func TestSweepExpiresRequestsGrantsAndDeliveries(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 30, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g1", "alpha", "files", "send", 5*time.Minute, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g2", "beta", "files", "send", 20*time.Minute, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GrantWindow(ctx, "g3", "alpha", "web", "send", 5*time.Minute, "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDelivery(ctx, "d1"); err != nil {
		t.Fatal(err)
	}

	clk.Advance(11 * time.Minute) // r1 (10 min), g1 and g3 are due; g2 is not
	ended, err := s.Sweep(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// beta's grant of "files" has not ended.
	slices.SortFunc(ended, func(a, b BotServer) int { return strings.Compare(a.Server, b.Server) })
	if want := []BotServer{{"alpha", "files"}, {"alpha", "web"}}; !slices.Equal(ended, want) {
		t.Errorf("Sweep() = %v, want %v", ended, want)
	}
	if holders, err := s.GrantHolders(ctx, "files"); err != nil || !slices.Equal(holders, []string{"beta"}) {
		t.Errorf("GrantHolders(files) = %v, %v, want [beta]", holders, err)
	}
	if r, _ := s.GetRequest(ctx, "r1"); r.State != StateExpired {
		t.Errorf("request r1 after Sweep = %q, want expired", r.State)
	}
	if grants, _ := s.ListGrants(ctx); len(grants) != 1 || grants[0].ID != "g2" {
		t.Errorf("grants after Sweep = %+v, want only g2", grants)
	}
	if known, _ := s.DeliveryKnown(ctx, "d1"); !known {
		t.Error("delivery d1 forgotten after 11 minutes, want it kept for a day")
	}

	clk.Advance(25 * time.Hour)
	if _, err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if known, _ := s.DeliveryKnown(ctx, "d1"); known {
		t.Error("delivery d1 still known after a day, want it swept")
	}
}

func TestConsumeOnceIgnoresOtherArguments(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, UnlockRequest{ID: "r1", Code: "ABC234", Bot: "alpha", Server: "mail", Tool: "send", ArgHash: "h1",
		ExpiresAt: clk.Now().Add(10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: time.Minute, Via: "cli", Actor: "cli"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ bot, server, tool, hash string }{
		{"beta", "mail", "send", "h1"}, {"alpha", "files", "send", "h1"}, {"alpha", "mail", "read", "h1"}, {"alpha", "mail", "send", "h2"},
	} {
		if ok, err := s.ConsumeOnce(ctx, tc.bot, tc.server, tc.tool, tc.hash); err != nil || ok {
			t.Errorf("ConsumeOnce(%+v) = %v, %v; want no match", tc, ok, err)
		}
	}
	if ok, err := s.ConsumeOnce(ctx, "alpha", "mail", "send", "h1"); err != nil || !ok {
		t.Errorf("ConsumeOnce(exact) = %v, %v; want the grant", ok, err)
	}
}

// Every method reports a closed database as an error and never panics, so
// that a failing disk or a stopped store cannot be mistaken for "nothing
// found".
func TestClosedStoreReportsErrors(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	req := newReq("r1", "alpha", "mail", 30, clk.Now())
	calls := map[string]func(context.Context) error{
		"CreateClient":      func(c context.Context) error { return s.CreateClient(c, "a", "h", "p", "x") },
		"RotateClient":      func(c context.Context) error { return s.RotateClient(c, "a", "h", "p", "x") },
		"RevokeClient":      func(c context.Context) error { return s.RevokeClient(c, "a", "x") },
		"ClientsByPrefix":   func(c context.Context) error { _, err := s.ClientsByPrefix(c, "p"); return err },
		"ListClients":       func(c context.Context) error { _, err := s.ListClients(c); return err },
		"CountActiveClient": func(c context.Context) error { _, err := s.CountActiveClients(c); return err },
		"TouchClient":       func(c context.Context) error { return s.TouchClient(c, "a") },
		"Audit":             func(c context.Context) error { return s.Audit(c, AuditEntry{Event: "e"}) },
		"ListAudit":         func(c context.Context) error { _, err := s.ListAudit(c, 1, ""); return err },
		"AuditPage":         func(c context.Context) error { _, _, err := s.AuditPage(c, 1, 0); return err },
		"CreateRequest":     func(c context.Context) error { _, _, err := s.CreateRequest(c, req); return err },
		"SetRun":            func(c context.Context) error { return s.SetRun(c, "r1", "run", "") },
		"GetRequest":        func(c context.Context) error { _, err := s.GetRequest(c, "r1"); return err },
		"RequestByRun":      func(c context.Context) error { _, err := s.RequestByRun(c, "run"); return err },
		"ListRequests":      func(c context.Context) error { _, err := s.ListRequests(c, false); return err },
		"Decide":            func(c context.Context) error { _, err := s.Decide(c, Decision{RequestID: "r1"}); return err },
		"ListCancelable":    func(c context.Context) error { _, err := s.ListCancelable(c, 1); return err },
		"MarkCancelDone":    func(c context.Context) error { return s.MarkCancelDone(c, "r1") },
		"EndRequest":        func(c context.Context) error { return s.EndRequest(c, "r1", "x", "") },
		"GrantWindow": func(c context.Context) error {
			_, err := s.GrantWindow(c, "g", "a", "m", "send", time.Minute, "cli", "cli")
			return err
		},
		"WindowUntil":    func(c context.Context) error { _, _, err := s.WindowUntil(c, "a", "m", "send"); return err },
		"ConsumeOnce":    func(c context.Context) error { _, err := s.ConsumeOnce(c, "a", "m", "t", "h"); return err },
		"HasOnce":        func(c context.Context) error { _, err := s.HasOnce(c, "a", "m", "t", "h"); return err },
		"LastDenial":     func(c context.Context) error { _, _, err := s.LastDenial(c, "a", "m"); return err },
		"RevokeGrants":   func(c context.Context) error { _, err := s.RevokeGrants(c, "a", "m", "x"); return err },
		"ListGrants":     func(c context.Context) error { _, err := s.ListGrants(c); return err },
		"GrantHolders":   func(c context.Context) error { _, err := s.GrantHolders(c, "m"); return err },
		"Sweep":          func(c context.Context) error { _, err := s.Sweep(c); return err },
		"DeliveryKnown":  func(c context.Context) error { _, err := s.DeliveryKnown(c, "d"); return err },
		"RecordDelivery": func(c context.Context) error { return s.RecordDelivery(c, "d") },
		"GetOperator":    func(c context.Context) error { _, err := s.GetOperator(c); return err },
		"SetPassword":    func(c context.Context) error { return s.SetPassword(c, "h", "x") },
		"SetTOTP":        func(c context.Context) error { return s.SetTOTP(c, "s", 1, "x") },
		"UseTOTPStep":    func(c context.Context) error { _, err := s.UseTOTPStep(c, 1); return err },
		"CreateSession":  func(c context.Context) error { _, err := s.CreateSession(c, "t", "c"); return err },
		"GetSession":     func(c context.Context) error { _, err := s.GetSession(c, "t"); return err },
		"TouchSession":   func(c context.Context) error { return s.TouchSession(c, "t", true) },
		"DeleteSession":  func(c context.Context) error { return s.DeleteSession(c, "t") },
		"SweepSessions":  func(c context.Context) error { return s.SweepSessions(c, clk.Now(), clk.Now()) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			if err := call(ctx); err == nil {
				t.Errorf("%s on a closed store error = nil, want an error", name)
			} else if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotPending) {
				t.Errorf("%s on a closed store = %v, want a database error and not %q", name, err, "not found")
			}
		})
	}
}
