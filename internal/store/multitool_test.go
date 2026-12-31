package store

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/clock"
)

func listReq(id, bot string, now time.Time, tools ...string) UnlockRequest {
	return UnlockRequest{ID: id, Code: "ABC234", Bot: bot, Server: "mail", Tools: tools, Minutes: 30, ExpiresAt: now.Add(10 * time.Minute)}
}

func createList(t *testing.T, s *Store, clk *clock.Fake, id, bot string, tools ...string) {
	t.Helper()
	if _, created, err := s.CreateRequest(t.Context(), listReq(id, bot, clk.Now(), tools...)); err != nil || !created {
		t.Fatalf("CreateRequest(%s) = created %v, %v", id, created, err)
	}
}

func grantList(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.Decide(t.Context(), Decision{RequestID: id, Grant: true, Duration: 30 * time.Minute, Via: "cli", Actor: "op", Detail: "minutes=30"}); err != nil {
		t.Fatalf("Decide(%s) = %v", id, err)
	}
}

func grantedTools(t *testing.T, s *Store, bot string) []string {
	t.Helper()
	windows, err := s.ActiveWindows(t.Context(), bot, "mail", "")
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for _, w := range windows {
		tools = append(tools, w.Tool)
	}
	slices.Sort(tools)
	return slices.Compact(tools)
}

func TestMultiToolRequestKeepsItsList(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "send", "delete")
	r, err := s.GetRequest(t.Context(), "r1")
	if err != nil || r.Tool != "" || !slices.Equal(r.Tools, []string{"send", "delete"}) || r.ToolNames() != "send, delete" {
		t.Fatalf("GetRequest() = %+v, %v, want the list in order and no single tool", r, err)
	}
	// A list that some reader could show or grant in part is not stored.
	for name, bad := range map[string]UnlockRequest{
		"one tool":        listReq("x", "beta", clk.Now(), "send"),
		"an empty name":   listReq("x", "beta", clk.Now(), "send", ""),
		"tool and tools":  {ID: "x", Bot: "beta", Server: "mail", Tool: "send", Tools: []string{"send", "delete"}, Minutes: 30, ExpiresAt: clk.Now().Add(time.Hour)},
		"for single call": {ID: "x", Bot: "beta", Server: "mail", Tools: []string{"send", "delete"}, ExpiresAt: clk.Now().Add(time.Hour)},
	} {
		if _, created, err := s.CreateRequest(t.Context(), bad); err == nil || created {
			t.Errorf("%s: created %v, %v, want an error", name, created, err)
		}
	}
}

func TestMultiToolGrantIsOnePerTool(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "send", "delete")
	grantList(t, s, "r1")
	grants, err := s.ListGrants(t.Context())
	if err != nil || len(grants) != 2 {
		t.Fatalf("ListGrants() = %+v, %v, want two", grants, err)
	}
	if a, b := grants[0], grants[1]; a.ID == b.ID || a.RequestID != "r1" || b.RequestID != "r1" || !a.ExpiresAt.Equal(b.ExpiresAt) || a.Kind != KindWindow || b.Kind != KindWindow {
		t.Errorf("grants = %+v, want IDs of their own, the same request and the same end", grants)
	}
	if got := grantedTools(t, s, "alpha"); !slices.Equal(got, []string{"delete", "send"}) {
		t.Errorf("windows = %v, want delete and send", got)
	}
	if got := grantedTools(t, s, "beta"); len(got) != 0 {
		t.Errorf("windows of another bot = %v, want none", got)
	}
	entries, err := s.ListAudit(t.Context(), 10, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range slices.Backward(entries) {
		got = append(got, e.Event+"|"+e.Tool+"|"+e.Detail)
	}
	want := []string{"request_created||minutes=30 tools=send, delete", "granted_via_cli|send|minutes=30", "granted_via_cli|delete|minutes=30"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("audit (-want +got):\n%s", diff)
	}
}

// If the second grant cannot be written there is no first one either, and the
// request is still open.
func TestMultiToolGrantIsAllOrNothing(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "send", "delete")
	if _, err := s.db.ExecContext(t.Context(), `CREATE TRIGGER fail_second BEFORE INSERT ON grants WHEN NEW.tool = 'delete'
		BEGIN SELECT RAISE(ABORT, 'no second grant'); END`); err != nil {
		t.Fatal(err)
	}
	var events []GrantEvent
	s.SetGrantObserver(func(e GrantEvent) { events = append(events, e) })
	_, err := s.Decide(t.Context(), Decision{RequestID: "r1", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"})
	if err == nil || !strings.Contains(err.Error(), "no second grant") {
		t.Fatalf("Decide() = %v, want the failure of the second grant", err)
	}
	if got := grantedTools(t, s, "alpha"); len(got) != 0 || len(events) != 0 {
		t.Errorf("windows %v, events %+v after a failed decision, want none", got, events)
	}
	if r, err := s.GetRequest(t.Context(), "r1"); err != nil || r.State != StatePending {
		t.Errorf("request = %+v, %v, want it still pending", r, err)
	}
}

// Granting, expiry and revocation of a list are one event each, so that the
// bot is woken once.
func TestMultiToolEventsAreBundled(t *testing.T) {
	list := []string{"send", "delete"}
	end := map[string]func(*Store, *clock.Fake) error{
		"expiry": func(s *Store, clk *clock.Fake) error {
			clk.Advance(31 * time.Minute)
			_, err := s.Sweep(t.Context())
			return err
		},
		"lock": func(s *Store, _ *clock.Fake) error {
			_, err := s.RevokeGrants(t.Context(), "alpha", "mail", "alpha")
			return err
		},
		"lowered limit": func(s *Store, _ *clock.Fake) error {
			_, _, err := s.ClampWindows(t.Context(), "mail", 0)
			return err
		},
		"revoked token": func(s *Store, _ *clock.Fake) error { return s.RevokeClient(t.Context(), "alpha", "op") },
	}
	for name, finish := range end {
		t.Run(name, func(t *testing.T) {
			s, clk := openFake(t)
			if err := s.CreateClient(t.Context(), "alpha", "hash", "mcp_a", "op"); err != nil {
				t.Fatal(err)
			}
			var got []GrantEvent
			s.SetGrantObserver(func(e GrantEvent) { got = append(got, e) })
			createList(t, s, clk, "r1", "alpha", list...)
			grantList(t, s, "r1")
			if len(got) != 1 || got[0].Change != GrantGranted || got[0].Tool != "" || !slices.Equal(got[0].Tools, list) {
				t.Fatalf("events after granting = %+v, want one with both tools", got)
			}
			// Two grants without a request are no list.
			for _, tool := range []string{"x", "y"} {
				if _, err := s.GrantWindow(t.Context(), "adv-"+tool, "alpha", "mail", tool, 30*time.Minute, "cli", "op"); err != nil {
					t.Fatal(err)
				}
			}
			got = nil
			if err := finish(s, clk); err != nil {
				t.Fatal(err)
			}
			var lists, singles int
			for _, e := range got {
				switch {
				case slices.Equal(e.Tools, list) && e.Tool == "" && e.RequestID == "r1" && e.Change != GrantGranted:
					lists++
				case e.Tools == nil && (e.Tool == "x" || e.Tool == "y"):
					singles++
				}
			}
			if len(got) != 3 || lists != 1 || singles != 2 {
				t.Errorf("events = %+v, want one for the list and one for each grant in advance", got)
			}
		})
	}
}

// If only a part of a list ends, the event names exactly that part.
func TestMultiToolEventNamesTheEndedTools(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "a", "b", "c")
	grantList(t, s, "r1")
	if _, err := s.db.ExecContext(t.Context(), `UPDATE grants SET expires_at = expires_at + 60000 WHERE tool = 'b'`); err != nil {
		t.Fatal(err)
	}
	var got []GrantEvent
	s.SetGrantObserver(func(e GrantEvent) { got = append(got, e) })
	clk.Advance(30 * time.Minute)
	if _, err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !slices.Equal(got[0].Tools, []string{"a", "c"}) {
		t.Errorf("events = %+v, want one that names a and c", got)
	}
}

func TestMultiToolSupersedesASingleCallOfTheList(t *testing.T) {
	for tool, want := range map[string]bool{"delete": true, "other": false} {
		s, clk := openFake(t)
		single := newReq("r-once", "alpha", "mail", 0, clk.Now())
		single.Tool = tool
		if _, _, err := s.CreateRequest(t.Context(), single); err != nil {
			t.Fatal(err)
		}
		r, created, err := s.CreateRequest(t.Context(), listReq("r-list", "alpha", clk.Now(), "send", "delete"))
		if err != nil || created != want || (r.ID == "r-list") != want {
			t.Errorf("open call of %q: request %s, created %v, %v, want replaced %v", tool, r.ID, created, err, want)
		}
	}
}

func TestMultiToolDenialCountsForEveryTool(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "send", "delete")
	if _, err := s.Decide(t.Context(), Decision{RequestID: "r1", Via: "cli", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	for tool, want := range map[string]bool{"send": true, "delete": true, "del": false, "send, delete": false} {
		if at, ok, err := s.LastDeniedCall(t.Context(), "alpha", "mail", tool); err != nil || ok != want || ok && !at.Equal(clk.Now()) {
			t.Errorf("LastDeniedCall(%q) = %v, %v, %v, want %v", tool, at, ok, err, want)
		}
	}
}

// The migration leaves the requests of an older version as they are, and code
// that does not know the list finds no tool to grant.
func TestMigrationOfRequestsToToolLists(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "data")
	oldDatabase(t, dir, 9, now)
	s, err := Open(t.Context(), dir, clock.NewFake(now))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.GetRequest(t.Context(), "r-pending")
	if err != nil || r.State != StatePending || r.Tool != "send" || r.Tools != nil || r.ToolNames() != "send" || r.RunID != "run-pending" {
		t.Fatalf("request after the migration = %+v, %v, want it unchanged", r, err)
	}
	if _, err := s.Decide(t.Context(), Decision{RequestID: "r-pending", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"}); err != nil {
		t.Fatal(err)
	}
	grants, err := s.ListGrants(t.Context())
	if err != nil || len(grants) != 1 || grants[0].ID != "r-pending" || grants[0].Tool != "send" {
		t.Errorf("grants = %+v, %v, want one with the ID of the request", grants, err)
	}
}

func TestMultiToolWithoutItsListGrantsNothing(t *testing.T) {
	s, clk := openFake(t)
	createList(t, s, clk, "r1", "alpha", "send", "delete")
	if _, err := s.db.ExecContext(t.Context(), `UPDATE unlock_requests SET tools = ''`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(t.Context(), Decision{RequestID: "r1", Grant: true, Duration: time.Hour, Via: "cli", Actor: "op"}); !errors.Is(err, ErrToolRequired) {
		t.Errorf("Decide() = %v, want ErrToolRequired", err)
	}
	if got := grantedTools(t, s, "alpha"); len(got) != 0 {
		t.Errorf("windows = %v, want none", got)
	}
}
