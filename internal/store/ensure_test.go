package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The token of a revoked bot is refused with a reason and without the token.
func TestEnsureClientTokenOfRevokedBot(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if err := s.CreateClient(ctx, "old", "hash-old", "pfx-old", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeClient(ctx, "old", "cli"); err != nil {
		t.Fatal(err)
	}
	_, err := s.EnsureClient(ctx, "new", "hash-old", "pfx-old", "provision")
	if !errors.Is(err, ErrTokenInUse) {
		t.Fatalf("EnsureClient() error = %v, want ErrTokenInUse", err)
	}
	if msg := err.Error(); !strings.Contains(msg, `revoked bot "old"`) || strings.Contains(msg, "hash-old") || strings.Contains(msg, "pfx-old") {
		t.Errorf("error = %q, want the revoked bot named and nothing of the token", msg)
	}
	clients, err := s.ListClients(ctx)
	if err != nil || len(clients) != 1 || !clients[0].Disabled {
		t.Errorf("clients = %+v, %v, want only the revoked bot", clients, err)
	}
}

// A bot made by EnsureClient inherits no window and no request that is left
// under its name, as with CreateClient; an existing bot keeps its own.
func TestEnsureClientInheritsNothing(t *testing.T) {
	s, clk := openFake(t)
	leave := func(prefix string) {
		t.Helper()
		createList(t, s, clk, prefix+"-granted", "alpha", "a", "b")
		grantList(t, s, prefix+"-granted")
		if _, _, err := s.CreateRequest(t.Context(), newReq(prefix+"-open", "alpha", "other", 10, clk.Now())); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (grants, open int) {
		t.Helper()
		g, err := s.ListGrants(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.ListRequests(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		return len(g), len(r)
	}
	var events []GrantEvent
	s.SetGrantObserver(func(e GrantEvent) { events = append(events, e) })

	leave("stray")
	clk.Advance(time.Second)
	events = nil
	if got, err := s.EnsureClient(t.Context(), "alpha", "hash", "pfx", "provision"); err != nil || got != ClientCreated {
		t.Fatalf("EnsureClient() = %v, %v, want ClientCreated", got, err)
	}
	if g, r := count(); g != 0 || r != 0 {
		t.Errorf("the new bot inherited %d grants and %d open requests, want none", g, r)
	}
	if len(events) != 1 || events[0].Change != GrantRevoked || events[0].Actor != "provision" || len(events[0].Tools) != 2 {
		t.Errorf("events = %+v, want one revoke of both tools by provision", events)
	}

	leave("own")
	events = nil
	if got, err := s.EnsureClient(t.Context(), "alpha", "hash", "pfx", "provision"); err != nil || got != ClientUnchanged {
		t.Fatalf("second EnsureClient() = %v, %v, want ClientUnchanged", got, err)
	}
	if g, r := count(); g != 2 || r != 1 || len(events) != 0 {
		t.Errorf("an existing bot has %d grants, %d open requests, events %+v; want 2, 1 and none", g, r, events)
	}
}
