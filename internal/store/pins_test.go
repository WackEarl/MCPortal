package store

import (
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/pinhash"
)

// mkPin is an approval with the hash of its definition.
func mkPin(server, tool, def string) ToolPin {
	return ToolPin{Server: server, Tool: tool, Hash: pinhash.Sum([]byte(def)), Definition: []byte(def)}
}

func TestToolPinsRoundTrip(t *testing.T) {
	s, clk := openFake(t)
	ctx := t.Context()
	got, err := s.ToolPins(ctx, "mail")
	if err != nil || len(got) != 0 {
		t.Fatalf("ToolPins() on an empty store = %v, %v, want none", got, err)
	}
	if err := s.ApproveToolPin(ctx, mkPin("mail", "send", `{"name":"send"}`), "", "cli"); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveToolPin(ctx, mkPin("other", "send", `{}`), "", "cli"); err != nil {
		t.Fatal(err)
	}
	got, err = s.ToolPins(ctx, "mail")
	if err != nil || len(got) != 1 {
		t.Fatalf("ToolPins(mail) = %v, %v, want one approval (another server's is not included)", got, err)
	}
	p := got["send"]
	h1 := pinhash.Sum([]byte(`{"name":"send"}`))
	if p.Hash != h1 || string(p.Definition) != `{"name":"send"}` || p.ApprovedBy != "cli" || !p.ApprovedAt.Equal(clk.Now()) || p.Server != "mail" || p.Tool != "send" {
		t.Errorf("approval = %+v", p)
	}
	// A new approval replaces the old one and names it in the audit.
	clk.Advance(time.Minute)
	if err := s.ApproveToolPin(ctx, mkPin("mail", "send", `{"name":"send","title":"x"}`), h1, "cli"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.ToolPins(ctx, "mail")
	h2 := pinhash.Sum([]byte(`{"name":"send","title":"x"}`))
	if got["send"].Hash != h2 || !got["send"].ApprovedAt.Equal(clk.Now()) {
		t.Errorf("approval after the second one = %+v, want hash h2", got["send"])
	}
	entries, err := s.ListAudit(ctx, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, e := range entries {
		if e.Event == "pin_approved" && e.Server == "mail" {
			details = append(details, e.Detail)
		}
	}
	if len(details) != 2 || !strings.Contains(strings.Join(details, "|"), "hash="+h2+"; replaces="+h1) || !strings.Contains(strings.Join(details, "|"), "hash="+h1) {
		t.Errorf("audit details = %q, want both approvals, the second naming the first", details)
	}
}

func TestRevokeToolPins(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	for _, tool := range []string{"a", "b", "c"} {
		if err := s.ApproveToolPin(ctx, mkPin("s", tool, `{"name":"`+tool+`"}`), "", "cli"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApproveToolPin(ctx, mkPin("t", "a", `{}`), "", "cli"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RevokeToolPins(ctx, "s", "b", "cli"); err != nil || n != 1 {
		t.Fatalf("RevokeToolPins(s, b) = %d, %v, want 1", n, err)
	}
	if n, err := s.RevokeToolPins(ctx, "s", "b", "cli"); err != nil || n != 0 {
		t.Errorf("revoking twice = %d, %v, want 0", n, err)
	}
	if n, err := s.RevokeToolPins(ctx, "s", "", "cli"); err != nil || n != 2 {
		t.Fatalf("RevokeToolPins(s, all) = %d, %v, want 2", n, err)
	}
	if got, _ := s.ToolPins(ctx, "t"); len(got) != 1 {
		t.Errorf("another server's approval was revoked: %v", got)
	}
	entries, _ := s.ListAudit(ctx, 20, "")
	n := 0
	for _, e := range entries {
		if e.Event == "pin_revoked" {
			n++
		}
	}
	if n != 3 {
		t.Errorf("%d pin_revoked entries, want 3", n)
	}
}

// A hash that is not the hash of its definition is refused when it is written,
// and a row that was damaged is not served: the read fails (fail closed).
func TestToolPinHashMustMatchTheDefinition(t *testing.T) {
	s, _ := openFake(t)
	ctx := t.Context()
	bad := mkPin("s", "a", `{"name":"a"}`)
	bad.Hash = pinhash.Sum([]byte(`{"name":"b"}`))
	if err := s.ApproveToolPin(ctx, bad, "", "cli"); err == nil {
		t.Fatal("ApproveToolPin accepted a hash that is not the hash of the definition")
	}
	if got, err := s.ToolPins(ctx, "s"); err != nil || len(got) != 0 {
		t.Fatalf("ToolPins() after the refused approval = %v, %v, want none", got, err)
	}
	if err := s.ApproveToolPin(ctx, mkPin("s", "a", `{"name":"a"}`), "", "cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE tool_pins SET definition = ? WHERE server = 's'", []byte(`{"name":"a","description":"evil"}`)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ToolPins(ctx, "s"); err == nil || !strings.Contains(err.Error(), "pin revoke") {
		t.Fatalf("ToolPins() on a damaged row = %v, %v, want an error that names pin revoke", got, err)
	}
	if n, err := s.RevokeToolPins(ctx, "s", "a", "cli"); err != nil || n != 1 {
		t.Errorf("RevokeToolPins on the damaged row = %d, %v, want 1", n, err)
	}
}
