package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestOperatorPasswordAndTOTP(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	if _, err := s.GetOperator(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetOperator() before passwd = %v, want ErrNotFound", err)
	}
	if err := s.SetTOTP(ctx, "sealed", 1, "cli"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetTOTP() without operator = %v, want ErrNotFound", err)
	}
	if err := s.SetPassword(ctx, "hash1", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSession(ctx, "sess1", "csrf"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPassword(ctx, "hash2", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "sess1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("session after a password change = %v, want ended", err)
	}
	if _, err := s.CreateSession(ctx, "sess2", "csrf"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTOTP(ctx, "sealed", 100, "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "sess2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("session after enabling TOTP = %v, want ended", err)
	}
	op, err := s.GetOperator(ctx)
	if err != nil || op.PasswordHash != "hash2" || op.TOTPSecret != "sealed" || op.TOTPLastStep != 100 {
		t.Errorf("GetOperator() = %+v, %v", op, err)
	}
	// Each time step works once; the confirmation step is used already.
	for _, tc := range []struct {
		step int64
		want bool
	}{{100, false}, {99, false}, {101, true}, {101, false}, {102, true}} {
		if got, err := s.UseTOTPStep(ctx, tc.step); err != nil || got != tc.want {
			t.Errorf("UseTOTPStep(%d) = %v, %v; want %v", tc.step, got, err, tc.want)
		}
	}
	entries, err := s.ListAudit(ctx, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, e := range entries {
		events = append(events, e.Event)
	}
	if got := strings.Join(events, ","); got != "totp_enabled,password_changed,password_changed" {
		t.Errorf("audit = %s", got)
	}
}

func TestSessions(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, err := s.CreateSession(ctx, "a", "csrf-a"); err != nil {
		t.Fatal(err)
	}
	start := clk.Now()
	clk.Advance(10 * time.Minute)
	if err := s.TouchSession(ctx, "a", false); err != nil {
		t.Fatal(err)
	}
	se, err := s.GetSession(ctx, "a")
	if err != nil || se.CSRF != "csrf-a" || !se.AuthAt.Equal(start) || !se.LastSeenAt.Equal(clk.Now()) {
		t.Errorf("GetSession() = %+v, %v", se, err)
	}
	if err := s.TouchSession(ctx, "a", true); err != nil {
		t.Fatal(err)
	}
	if se, _ := s.GetSession(ctx, "a"); !se.AuthAt.Equal(clk.Now()) {
		t.Errorf("AuthAt after reauth = %v, want %v", se.AuthAt, clk.Now())
	}
	if _, err := s.CreateSession(ctx, "b", "csrf-b"); err != nil {
		t.Fatal(err)
	}
	clk.Advance(31 * time.Minute)
	if err := s.TouchSession(ctx, "b", false); err != nil {
		t.Fatal(err)
	}
	if err := s.SweepSessions(ctx, clk.Now().Add(-30*time.Minute), clk.Now().Add(-8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("idle session a = %v, want swept", err)
	}
	if _, err := s.GetSession(ctx, "b"); err != nil {
		t.Errorf("active session b = %v, want kept", err)
	}
	if err := s.DeleteSession(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted session b = %v", err)
	}
}

// Arguments of single-call requests are kept only while they are pending.
func TestArgumentsLiveOnlyWhilePending(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	for i, end := range []func(id string) error{
		func(id string) error {
			_, err := s.Decide(ctx, Decision{RequestID: id, Grant: true, Duration: time.Minute, Via: "cli", Actor: "cli"})
			return err
		},
		func(id string) error {
			_, err := s.Decide(ctx, Decision{RequestID: id, Via: "cli", Actor: "cli"})
			return err
		},
		func(id string) error { return s.EndRequest(ctx, id, "approk", "expired") },
		func(string) error { clk.Advance(11 * time.Minute); _, err := s.Sweep(ctx); return err },
	} {
		r := newReq("r"+string(rune('0'+i)), "bot"+string(rune('0'+i)), "mail", 0, clk.Now())
		r.Arguments, r.ArgsSize = `{"to":"x"}`, 10
		if _, _, err := s.CreateRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.GetRequest(ctx, r.ID); got.Arguments != `{"to":"x"}` || got.ArgsSize != 10 {
			t.Fatalf("pending request %d arguments = %q/%d", i, got.Arguments, got.ArgsSize)
		}
		if err := end(r.ID); err != nil {
			t.Fatalf("end %d: %v", i, err)
		}
		if got, _ := s.GetRequest(ctx, r.ID); got.Arguments != "" || got.State == StatePending {
			t.Errorf("request %d after it ended: state %s, arguments %q; want none", i, got.State, got.Arguments)
		}
	}
	big := newReq("big", "big", "mail", 0, clk.Now())
	big.Arguments, big.ArgsSize = strings.Repeat("x", MaxStoredArguments+1), MaxStoredArguments+1
	if r, _, err := s.CreateRequest(ctx, big); err != nil || r.Arguments != "" {
		t.Errorf("CreateRequest(9 KiB arguments) stored %d bytes, %v; want none", len(r.Arguments), err)
	}
	if got, _ := s.GetRequest(ctx, "big"); got.Arguments != "" || got.ArgsSize != MaxStoredArguments+1 {
		t.Errorf("stored big request = %d bytes, size %d", len(got.Arguments), got.ArgsSize)
	}
}

func TestDecideWindowForSingleCallRequest(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	if _, _, err := s.CreateRequest(ctx, newReq("r1", "alpha", "mail", 0, clk.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "r1", Grant: true, Duration: 30 * time.Minute, Via: "password", Actor: "operator", Window: true}); err != nil {
		t.Fatal(err)
	}
	until, ok, err := windowUntil(ctx, s, "alpha", "mail", "send")
	if err != nil || !ok || !until.Equal(clk.Now().Add(30*time.Minute)) {
		t.Errorf("windowUntil() = %v, %v, %v; want a 30 min window", until, ok, err)
	}
}

func TestInitPassword(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	created, err := s.InitPassword(ctx, "hash1", "provision")
	if err != nil || !created {
		t.Fatalf("InitPassword() on an empty store = %v, %v, want true", created, err)
	}
	if err := s.SetTOTP(ctx, "sealed", 7, "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateSession(ctx, "sess1", "csrf"); err != nil { // after SetTOTP, which ends all sessions
		t.Fatal(err)
	}
	before, err := s.GetOperator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	created, err = s.InitPassword(ctx, "hash2", "provision")
	if err != nil || created {
		t.Errorf("InitPassword() with a password set = %v, %v, want false", created, err)
	}
	after, err := s.GetOperator(ctx)
	if err != nil || after != before || after.PasswordHash != "hash1" || after.TOTPSecret != "sealed" {
		t.Errorf("operator after InitPassword() = %+v, %v, want it unchanged (%+v)", after, err, before)
	}
	if _, err := s.GetSession(ctx, "sess1"); err != nil {
		t.Errorf("GetSession() after InitPassword() = %v: an existing password's sessions must stay", err)
	}
	audit, err := s.ListAudit(ctx, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	var inits int
	for _, e := range audit {
		if e.Actor == "provision" {
			inits++
		}
	}
	if inits != 1 {
		t.Errorf("audit entries of provision = %d, want 1 (only the real set)", inits)
	}
}
