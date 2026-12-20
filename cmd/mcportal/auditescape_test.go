package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
)

// Names that a bot writes reach the terminal of the operator in "audit" and in
// the line that tells a decision. They must not carry an escape sequence, a
// right-to-left mark or a line break there.
const (
	evilName = "e\x1b[31mRED\x1b]0;PWN\x07\u202eZ\nkind:    forged"
	// What evilName looks like when it is written out for one line.
	evilNameWritten = `e\u001b[31mRED\u001b]0;PWN\u0007\u202eZ\nkind:    forged`
)

func TestAuditWritesBotTextSafely(t *testing.T) {
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x"}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Every text field of an entry except the bot, which a filter looks for.
	err = db.Audit(t.Context(), store.AuditEntry{
		Actor: evilName, Event: evilName, Bot: evilName, Server: evilName, Tool: evilName,
		RequestID: evilName, Detail: evilName,
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	var out, errOut bytes.Buffer
	if code := run(t.Context(), []string{"audit"}, strings.NewReader(""), &out, &errOut, getenv); code != 0 {
		t.Fatalf("audit = %d, %q", code, errOut.String())
	}
	got := out.String()
	for _, bad := range []string{"\x1b", "\x07", "\u202e"} {
		if strings.Contains(got, bad) {
			t.Errorf("audit printed %q raw: %q", bad, got)
		}
	}
	// One entry is one line below the header; a line break in a name does not
	// start a line of its own.
	if lines := strings.Split(strings.TrimRight(got, "\n"), "\n"); len(lines) != 2 {
		t.Errorf("audit printed %d lines, want 2: %q", len(lines), got)
	}
	// Actor, event, bot, server, tool, request and detail: seven fields.
	if n := strings.Count(got, evilNameWritten); n != 7 {
		t.Errorf("audit wrote the name out %d times, want 7: %q", n, got)
	}
}

// The line that tells a decision names the bot, whose name is as free as a tool
// name.
func TestUnlockGrantWritesTheBotNameSafely(t *testing.T) {
	c := newArgsCLI(t, map[string]string{evilName: `{"to":"x"}`})
	code, out, errOut := c.run("unlock", "grant", c.reqs[evilName], "--yes")
	if code != 0 {
		t.Fatalf("unlock grant --yes = %d, %q", code, errOut)
	}
	if strings.ContainsAny(out, "\x1b\x07\u202e") || strings.Count(out, "\n") != 1 {
		t.Errorf("unlock grant printed the bot name raw: %q", out)
	}
	if !strings.HasPrefix(out, "granted: "+evilNameWritten+" on mail") {
		t.Errorf("unlock grant = %q, want the bot name written out", out)
	}
}
