package store

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestClientLifecycle(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if n, err := s.CountActiveClients(ctx); err != nil || n != 0 {
		t.Fatalf("CountActiveClients() on an empty store = %d, %v; want 0", n, err)
	}
	if err := s.CreateClient(ctx, "alpha", "hash-a", "pfx-a", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateClient(ctx, "alpha", "hash-x", "pfx-x", "cli"); !errors.Is(err, ErrExists) {
		t.Errorf("CreateClient(active name) = %v, want ErrExists", err)
	}
	if err := s.CreateClient(ctx, "beta", "hash-b", "pfx-a", "cli"); err != nil {
		t.Fatal(err)
	}

	list, err := s.ListClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range list {
		names = append(names, c.Name)
	}
	if !slices.Equal(names, []string{"alpha", "beta"}) {
		t.Errorf("ListClients() names = %v, want [alpha beta]", names)
	}
	if !list[0].LastUsedAt.IsZero() || list[0].Disabled || !list[0].CreatedAt.Equal(clk.Now().Truncate(time.Millisecond)) {
		t.Errorf("new client = %+v, want unused, enabled and created now", list[0])
	}

	byPrefix, err := s.ClientsByPrefix(ctx, "pfx-a")
	if err != nil || len(byPrefix) != 2 {
		t.Errorf("ClientsByPrefix(pfx-a) = %d clients, %v; want 2", len(byPrefix), err)
	}
	if none, err := s.ClientsByPrefix(ctx, "other"); err != nil || len(none) != 0 {
		t.Errorf("ClientsByPrefix(other) = %v, %v; want none", none, err)
	}

	clk.Advance(time.Minute)
	if err := s.TouchClient(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	list, _ = s.ListClients(ctx)
	if !list[0].LastUsedAt.Equal(clk.Now().Truncate(time.Millisecond)) || !list[1].LastUsedAt.IsZero() {
		t.Errorf("LastUsedAt = %v / %v, want only alpha touched", list[0].LastUsedAt, list[1].LastUsedAt)
	}

	// Rotating replaces the hash and prefix and resets the last use.
	if err := s.RotateClient(ctx, "alpha", "hash-a2", "pfx-a2", "cli"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ClientsByPrefix(ctx, "pfx-a2"); len(got) != 1 || got[0].TokenHash != "hash-a2" || !got[0].LastUsedAt.IsZero() {
		t.Errorf("after RotateClient: %+v, want the new hash and no last use", got)
	}
	if err := s.RotateClient(ctx, "nobody", "h", "p", "cli"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RotateClient(unknown) = %v, want ErrNotFound", err)
	}

	if err := s.RevokeClient(ctx, "beta", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeClient(ctx, "beta", "cli"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RevokeClient(already revoked) = %v, want ErrNotFound", err)
	}
	if err := s.RotateClient(ctx, "beta", "h", "p", "cli"); !errors.Is(err, ErrNotFound) {
		t.Errorf("RotateClient(revoked) = %v, want ErrNotFound", err)
	}
	if n, _ := s.CountActiveClients(ctx); n != 1 {
		t.Errorf("CountActiveClients() = %d, want 1", n)
	}
	if got, _ := s.ClientsByPrefix(ctx, "pfx-a"); len(got) != 0 {
		t.Errorf("ClientsByPrefix(pfx-a) = %v, want the revoked bot excluded", got)
	}

	// A revoked name can be used again; the new bot starts fresh.
	if err := s.CreateClient(ctx, "beta", "hash-b2", "pfx-b2", "cli"); err != nil {
		t.Errorf("CreateClient(revoked name) = %v, want it replaced", err)
	}
	if n, _ := s.CountActiveClients(ctx); n != 2 {
		t.Errorf("CountActiveClients() after re-creating = %d, want 2", n)
	}
}

func TestClientChangesAreAudited(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	for _, step := range []func() error{
		func() error { return s.CreateClient(ctx, "alpha", "h1", "p1", "cli") },
		func() error { return s.RotateClient(ctx, "alpha", "h2", "p2", "cli") },
		func() error { return s.RevokeClient(ctx, "alpha", "cli") },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := s.ListAudit(ctx, 10, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, e := range entries {
		events = append(events, e.Event)
		if e.Actor != "cli" {
			t.Errorf("audit entry %q actor = %q, want cli", e.Event, e.Actor)
		}
	}
	if want := []string{"token_revoked", "token_rotated", "token_created"}; !slices.Equal(events, want) {
		t.Errorf("audit events (newest first) = %v, want %v", events, want)
	}
	// The token itself or its hash never reaches the audit log.
	for _, e := range entries {
		if e.Detail == "h1" || e.Detail == "h2" {
			t.Errorf("audit entry %q leaks a token hash: %q", e.Event, e.Detail)
		}
	}
}
