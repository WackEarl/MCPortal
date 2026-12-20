package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/unlock"
)

// argsCLI is a CLI over a data directory that holds single-call requests.
type argsCLI struct {
	t    *testing.T
	run  func(args ...string) (code int, out, errOut string)
	reqs map[string]string // name -> request ID
}

// newArgsCLI asks as bot alpha for one call of send_mail per entry of calls.
func newArgsCLI(t *testing.T, calls map[string]string) *argsCLI {
	t.Helper()
	return newArgsCLITool(t, "send_mail", calls)
}

// newArgsCLITool is newArgsCLI for a call to the given tool, whose name the
// bot chooses.
func newArgsCLITool(t *testing.T, tool string, calls map[string]string) *argsCLI {
	t.Helper()
	cfg := writeConfig(t, `{"mcpServers": {"mail": {"command": "x", "unlock": {"maxMinutes": 30}}}}`)
	data := filepath.Join(t.TempDir(), "data")
	getenv := func(k string) string {
		return map[string]string{"MCPORTAL_CONFIG": cfg, "MCPORTAL_DATA": data}[k]
	}
	db, err := store.Open(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc := unlock.New(unlock.Options{Store: db, Limits: func(string) (int, bool) { return 30, true }})
	c := &argsCLI{t: t, reqs: map[string]string{}}
	// One open request per bot and server: one bot for each call.
	for name, args := range calls {
		le, ok := errors.AsType[*unlock.LockedError](svc.Gate(t.Context(), unlock.Call{Bot: name, Server: "mail", Tool: tool, Args: json.RawMessage(args)}))
		if !ok {
			t.Fatalf("Gate(%s) did not create a request", name)
		}
		c.reqs[name] = le.Request.ID
	}
	db.Close()
	c.run = func(args ...string) (int, string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
		return code, out.String(), errOut.String()
	}
	return c
}

// granted reports whether a single-call grant of the request exists, by
// listing the grants.
func (c *argsCLI) granted(name string) bool {
	c.t.Helper()
	_, out, _ := c.run("unlock", "list")
	for l := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(l); len(f) > 3 && f[1] == "once" && f[2] == name {
			return true
		}
	}
	return false
}

// The list shows what each single call is: its size and the beginning of its
// arguments, with control characters written out.
func TestUnlockListShowsTheArgumentsOfSingleCalls(t *testing.T) {
	long := `{"to":"ops@example.com","body":"` + strings.Repeat("z", 300) + `"}`
	c := newArgsCLI(t, map[string]string{
		"short":   `{"to":"ops@example.com"}`,
		"long":    long,
		"control": `{"note":"a\u001b[2Jb\u202ec"}`,
		"huge":    `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`,
	})
	_, out, _ := c.run("unlock", "list")
	lines := map[string]string{}
	for l := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 {
			lines[f[0]] = l
		}
	}
	if l := lines[c.reqs["short"]]; !strings.Contains(l, `{"to":"ops@example.com"}`) || !strings.Contains(l, "24 bytes") {
		t.Errorf("short call line = %q, want the size and the arguments", l)
	}
	if l := lines[c.reqs["long"]]; !strings.Contains(l, "bytes") || !strings.Contains(l, `{"body":"zzz`) || strings.Contains(l, strings.Repeat("z", 100)) || !strings.Contains(l, "…") {
		t.Errorf("long call line = %q, want the size and a cut beginning", l)
	}
	l := lines[c.reqs["control"]]
	if strings.ContainsAny(l, "\x1b\u202e") || !strings.Contains(l, `\u001b`) || !strings.Contains(l, `\u202e`) {
		t.Errorf("call with control characters line = %q, want them written out", l)
	}
	if l := lines[c.reqs["huge"]]; !strings.Contains(l, "too large to show") || strings.Contains(l, "xxxx") {
		t.Errorf("huge call line = %q, want the statement and no arguments", l)
	}
}

// show prints the whole call.
func TestUnlockShowPrintsTheCall(t *testing.T) {
	long := `{"to":"ops@example.com","body":"` + strings.Repeat("z", 300) + `"}`
	c := newArgsCLI(t, map[string]string{"long": long, "control": `{"note":"a\u001b[2Jb"}`})
	code, out, errOut := c.run("unlock", "show", c.reqs["long"])
	if code != 0 || errOut != "" {
		t.Fatalf("unlock show = %d, %q", code, errOut)
	}
	for _, want := range []string{"long", "mail", "send_mail", "single call", strings.Repeat("z", 300)} {
		if !strings.Contains(out, want) {
			t.Errorf("unlock show output lacks %.20q:\n%.400s", want, out)
		}
	}
	if _, out, _ := c.run("unlock", "show", c.reqs["control"]); strings.Contains(out, "\x1b") || !strings.Contains(out, `\u001b`) {
		t.Errorf("unlock show prints a control character: %q", out)
	}
	if code, _, errOut := c.run("unlock", "show", "no-such-id"); code != 1 || !strings.Contains(errOut, "no such request") {
		t.Errorf("show unknown = %d, %q", code, errOut)
	}
	if code, _, _ := c.run("unlock", "show"); code != 2 {
		t.Errorf("show without an ID = %d, want 2", code)
	}
}

// A single call is never granted blind: the CLI shows the arguments first and
// grants only on --yes. A time window and a denial need no arguments.
func TestUnlockGrantOfASingleCallNeedsToSeeIt(t *testing.T) {
	args := `{"to":"ops@example.com"}`
	c := newArgsCLI(t, map[string]string{"one": args, "two": args, "three": args})
	code, out, errOut := c.run("unlock", "grant", c.reqs["one"])
	if code == 0 || c.granted("one") {
		t.Fatalf("unlock grant without --yes = %d (granted %v), want it refused", code, c.granted("one"))
	}
	if !strings.Contains(out, args) || !strings.Contains(errOut, "--yes") {
		t.Errorf("unlock grant without --yes printed %q and %q, want the arguments and the hint", out, errOut)
	}
	if code, out, errOut := c.run("unlock", "grant", c.reqs["one"], "--yes"); code != 0 || !strings.HasPrefix(out, "granted:") || !c.granted("one") {
		t.Errorf("unlock grant --yes = %d, %q, %q (granted %v), want the grant", code, out, errOut, c.granted("one"))
	}
	if code, _, errOut := c.run("unlock", "grant", c.reqs["two"], "--minutes", "5"); code != 0 {
		t.Errorf("unlock grant --minutes = %d, %q, want a window without --yes", code, errOut)
	}
	if code, _, errOut := c.run("unlock", "deny", c.reqs["three"]); code != 0 {
		t.Errorf("unlock deny = %d, %q", code, errOut)
	}
}

// A call whose arguments cannot be shown is not granted as a single call at
// all, not even with --yes; the operator can grant a window or deny.
func TestUnlockGrantRefusesASingleCallThatCannotBeShown(t *testing.T) {
	c := newArgsCLI(t, map[string]string{
		"huge": `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`,
		"win":  `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`,
	})
	for _, extra := range [][]string{nil, {"--yes"}} {
		code, _, errOut := c.run(append([]string{"unlock", "grant", c.reqs["huge"]}, extra...)...)
		if code != 1 || !strings.Contains(errOut, "too large to show") || !strings.Contains(errOut, "--minutes") || c.granted("huge") {
			t.Errorf("unlock grant %v = %d, %q (granted %v), want it refused with the way out", extra, code, errOut, c.granted("huge"))
		}
	}
	if code, _, errOut := c.run("unlock", "show", c.reqs["huge"]); code != 0 || errOut != "" {
		t.Errorf("unlock show of a huge call = %d, %q", code, errOut)
	}
	if code, _, errOut := c.run("unlock", "grant", c.reqs["win"], "--minutes", "5"); code != 0 {
		t.Errorf("unlock grant --minutes = %d, %q, want a window", code, errOut)
	}
}

// The tool name is chosen by the bot, up to 128 bytes of any character while
// the tool list of the server is not known. Like the arguments it must not
// reach the terminal as it is: list, show and the confirmation of grant are
// what the operator decides by.
func TestUnlockOutputWritesTheToolNameSafely(t *testing.T) {
	tool := "e\x1b[31mRED\x1b]0;PWN\x07\u202eZ\nkind:    forged"
	c := newArgsCLITool(t, tool, map[string]string{"evil": `{"to":"x"}`})
	check := func(what, out string) {
		t.Helper()
		for _, bad := range []string{"\x1b", "\x07", "\u202e"} {
			if strings.Contains(out, bad) {
				t.Errorf("%s printed %q raw: %q", what, bad, out)
			}
		}
		if !strings.Contains(out, `\u001b[31mRED`) || !strings.Contains(out, `\u202e`) {
			t.Errorf("%s does not write the tool name out: %q", what, out)
		}
		if strings.Contains(out, "\nkind:    forged") {
			t.Errorf("%s lets the tool name start a line of its own: %q", what, out)
		}
	}
	_, out, _ := c.run("unlock", "list")
	check("unlock list", out)
	_, out, _ = c.run("unlock", "show", c.reqs["evil"])
	check("unlock show", out)
	_, out, _ = c.run("unlock", "grant", c.reqs["evil"])
	check("unlock grant (confirmation)", out)
	code, out, _ := c.run("unlock", "grant", c.reqs["evil"], "--yes")
	if code != 0 {
		t.Fatalf("unlock grant --yes = %d", code)
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\u202e") {
		t.Errorf("unlock grant --yes printed the tool name raw: %q", out)
	}
	_, out, _ = c.run("unlock", "list")
	check("unlock list (grants)", out)
}

// A request that is decided or has expired has lost its arguments; grant
// --yes on it says that it is not pending any more, not that the arguments
// are too large to show.
func TestUnlockGrantOfADecidedRequestSaysItIsNotPending(t *testing.T) {
	c := newArgsCLI(t, map[string]string{"gone": `{"to":"x"}`, "big": `{"data":"` + strings.Repeat("x", store.MaxStoredArguments) + `"}`})
	if code, _, errOut := c.run("unlock", "deny", c.reqs["gone"]); code != 0 {
		t.Fatalf("deny = %d %q", code, errOut)
	}
	if code, _, errOut := c.run("unlock", "deny", c.reqs["big"]); code != 0 {
		t.Fatalf("deny = %d %q", code, errOut)
	}
	for _, name := range []string{"gone", "big"} {
		for _, extra := range [][]string{{"--yes"}, nil} {
			code, _, errOut := c.run(append([]string{"unlock", "grant", c.reqs[name]}, extra...)...)
			if code != 1 || !strings.Contains(errOut, "not pending") || strings.Contains(errOut, "too large") {
				t.Errorf("grant of the denied request %q %v = %d, %q, want 'not pending'", name, extra, code, errOut)
			}
		}
	}
}
