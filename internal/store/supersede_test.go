package store

import (
	"sync"
	"testing"
)

// A window request for the tool of the open single-call request replaces it:
// the old one is expired (decided_via superseded), audited with the code of
// the new one, its run is not cancelled, and one request stays open.
func TestWindowRequestSupersedesTheSingleCallOfTheSameTool(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, created, err := s.CreateRequest(ctx, newReq("single", "alpha", "mail", 0, clk.Now())); err != nil || !created {
		t.Fatalf("CreateRequest(single) = %v, %v", created, err)
	}
	if err := s.SetRun(ctx, "single", "run-single", ""); err != nil {
		t.Fatal(err)
	}
	window := newReq("window", "alpha", "mail", 10, clk.Now())
	window.Code = "NEW999"
	got, created, err := s.CreateRequest(ctx, window)
	if err != nil || !created || got.ID != "window" || got.State != StatePending {
		t.Fatalf("CreateRequest(window) = %+v, %v, %v; want the new request created", got, created, err)
	}
	old, err := s.GetRequest(ctx, "single")
	if err != nil || old.State != StateExpired || old.DecidedVia != "superseded" || old.DecidedAt.IsZero() {
		t.Errorf("old request = %+v, %v; want expired via superseded", old, err)
	}
	open, err := s.ListRequests(ctx, true)
	if err != nil || len(open) != 1 || open[0].ID != "window" {
		t.Errorf("open requests = %+v, %v; want only the window", open, err)
	}
	var audited []AuditEntry
	all, err := s.ListAudit(ctx, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.Event == "unlock_superseded" {
			audited = append(audited, e)
		}
	}
	if len(audited) != 1 || audited[0].RequestID != "single" || audited[0].Detail != "NEW999" || audited[0].Bot != "alpha" || audited[0].Tool != "send" {
		t.Errorf("audit unlock_superseded = %+v; want one entry for the old request with the new code", audited)
	}
	// MCPortal does not cancel the run of the replaced request.
	if c, err := s.ListCancelable(ctx, 50); err != nil || len(c) != 0 {
		t.Errorf("ListCancelable() = %+v, %v; want none (the replaced request is not cancelled)", c, err)
	}
	// Nothing can be granted on the old request any more.
	if _, err := s.Decide(ctx, Decision{RequestID: "single", Grant: true, Duration: 600e9, Via: "approk", Actor: "approk"}); err == nil {
		t.Error("Decide(grant) on the replaced request succeeded")
	}
}

// Only a single call that a window for the same tool follows is replaced.
func TestOtherRequestsDoNotSupersede(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldMinutes int
		newMinutes int
		newTool    string
	}{
		{"window then window", 10, 20, "send"},
		{"single then single", 0, 0, "send"},
		{"window then single", 10, 0, "send"},
		{"single then window for another tool", 0, 10, "delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clk := openFake(t)
			ctx := t.Context()
			if _, _, err := s.CreateRequest(ctx, newReq("old", "alpha", "mail", tc.oldMinutes, clk.Now())); err != nil {
				t.Fatal(err)
			}
			nr := newReq("new", "alpha", "mail", tc.newMinutes, clk.Now())
			nr.Tool = tc.newTool
			got, created, err := s.CreateRequest(ctx, nr)
			if err != nil || created || got.ID != "old" {
				t.Errorf("CreateRequest(new) = %s, created %v, %v; want the open old request", got.ID, created, err)
			}
			if r, err := s.GetRequest(ctx, "old"); err != nil || r.State != StatePending {
				t.Errorf("old = %+v, %v; want still pending", r, err)
			}
		})
	}
}

// Another bot or another server never replaces a request.
func TestSupersedeIsPerBotAndServer(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("single", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	for i, other := range []UnlockRequest{newReq("w1", "beta", "mail", 10, clk.Now()), newReq("w2", "alpha", "cal", 10, clk.Now())} {
		if _, created, err := s.CreateRequest(ctx, other); err != nil || !created {
			t.Fatalf("case %d: CreateRequest = %v, %v", i, created, err)
		}
	}
	if r, err := s.GetRequest(ctx, "single"); err != nil || r.State != StatePending {
		t.Errorf("single = %+v, %v; want still pending", r, err)
	}
}

// Two window requests at once: exactly one request is open, the single call
// is replaced once, and one audit entry is written for it.
func TestConcurrentWindowRequestsLeaveOneOpenRequest(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("single", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var created []string
	for _, id := range []string{"w1", "w2", "w3", "w4"} {
		wg.Go(func() {
			r, ok, err := s.CreateRequest(ctx, newReq(id, "alpha", "mail", 10, clk.Now()))
			if err != nil {
				t.Errorf("CreateRequest(%s) = %v", id, err)
				return
			}
			if ok {
				mu.Lock()
				created = append(created, r.ID)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	open, err := s.ListRequests(ctx, true)
	if err != nil || len(open) != 1 || len(created) != 1 || open[0].ID != created[0] {
		t.Errorf("open = %+v (%v), created = %v; want exactly one open request, the one that was created", open, err, created)
	}
	all, err := s.ListAudit(ctx, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range all {
		if e.Event == "unlock_superseded" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d unlock_superseded entries, want 1", n)
	}
}
