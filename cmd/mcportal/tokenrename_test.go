package main

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/store"
)

const renameConfig = `{
	"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"command": "x"}},
	"roles": {"dev": {"servers": {"allow": ["a", "b"]}}, "ops": {"servers": {"allow": ["a", "c"]}}},
	"bots": {"alpha": {"role": "dev"}, "beta": {"role": "dev"}, "gamma": {"role": "dev"}, "opsbot": {"role": "ops"}},
	"events": {"watch": {"url": "http://127.0.0.1:1/x", "secret": "0123456789abcdef0123456789abcdef0123", "bots": ["alpha"]}}
}`

type renameLab struct {
	t     *testing.T
	data  string
	cfg   string
	token map[string]string
}

func newRenameLab(t *testing.T, cfgBody string) *renameLab {
	t.Helper()
	l := &renameLab{t: t, data: filepath.Join(t.TempDir(), "data"), cfg: writeConfig(t, cfgBody), token: map[string]string{}}
	for _, bot := range []string{"alpha", "gamma"} {
		code, out, errOut := l.cli("token", "create", bot)
		if code != 0 {
			t.Fatalf("token create %s = %d: %s", bot, code, errOut)
		}
		l.token[bot] = strings.TrimSpace(out)
	}
	return l
}

func (l *renameLab) cli(args ...string) (int, string, string) {
	l.t.Helper()
	var out, errOut bytes.Buffer
	getenv := func(k string) string { return map[string]string{"MCPORTAL_DATA": l.data, "MCPORTAL_CONFIG": l.cfg}[k] }
	code := run(l.t.Context(), args, strings.NewReader(""), &out, &errOut, getenv)
	return code, out.String(), errOut.String()
}

func (l *renameLab) db() *store.Store {
	l.t.Helper()
	db, err := store.Open(l.t.Context(), l.data, clock.Real())
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { db.Close() })
	return db
}

// snapshot is what a refused rename must leave as it was.
func (l *renameLab) snapshot() string {
	l.t.Helper()
	_, list, _ := l.cli("token", "list")
	_, audit, _ := l.cli("audit", "--limit", "500")
	db := l.db()
	defer db.Close()
	grants, _ := db.ListGrants(l.t.Context())
	requests, _ := db.ListRequests(l.t.Context(), false)
	states, _ := db.AccessStates(l.t.Context())
	return list + audit + strings.Repeat("g", len(grants)) + strings.Repeat("r", len(requests)) + strings.Repeat("s", len(states))
}

func TestTokenRenameRefusals(t *testing.T) {
	cases := map[string]struct {
		args   []string
		config string // "" = renameConfig
		code   int
		want   string
		setup  func(*renameLab)
	}{
		"A1 new name is an active bot": {args: []string{"alpha", "gamma"}, code: 1, want: "bot gamma exists"},
		"A2 new name is a revoked bot": {args: []string{"alpha", "beta"}, code: 1, want: "revoked bot beta", setup: func(l *renameLab) {
			l.cli("token", "create", "beta")
			l.cli("token", "revoke", "beta")
		}},
		"A3 old is missing":     {args: []string{"nobody", "beta"}, code: 1, want: "no active bot nobody"},
		"A3 old is revoked":     {args: []string{"alpha", "beta"}, code: 1, want: "no active bot alpha", setup: func(l *renameLab) { l.cli("token", "revoke", "alpha") }},
		"A4 same name":          {args: []string{"alpha", "alpha"}, code: 2, want: "the same"},
		"A4 path in the name":   {args: []string{"alpha", "../x"}, code: 2, want: "bot names use"},
		"A4 capital letters":    {args: []string{"alpha", "Beta"}, code: 2, want: "bot names use"},
		"A4 65 characters":      {args: []string{"alpha", strings.Repeat("x", 65)}, code: 2, want: "bot names use"},
		"A4 empty name":         {args: []string{"alpha", ""}, code: 2, want: "bot names use"},
		"A4 missing argument":   {args: []string{"alpha"}, code: 2, want: "usage: mcportal token rename"},
		"A4 unknown flag":       {args: []string{"alpha", "beta", "--force"}, code: 2, want: "usage: mcportal token rename"},
		"A5 entry for old only": {args: []string{"alpha", "fresh"}, code: 1, want: "bots.fresh has none"},
		"A5 with defaultRole": {args: []string{"alpha", "fresh"}, code: 1, want: "add the entry first",
			config: strings.Replace(renameConfig, `"bots"`, `"defaultRole": "ops", "bots"`, 1)},
		"A6 provision.bots.OLD": {args: []string{"alpha", "beta"}, code: 1, want: "provision.bots.alpha",
			config: strings.Replace(renameConfig, `"bots"`, `"provision": {"bots": {"alpha": {"tokenFile": "/run/secrets/alpha"}}}, "bots"`, 1)},
		"A8 config is not readable": {args: []string{"alpha", "beta", "--config", "/nonexistent/mcp.json"}, code: 1, want: "refused: the config is read"},
		"A8 config is invalid":      {args: []string{"alpha", "beta"}, config: `{"mcpServers": `, code: 1, want: "refused: the config is read"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body := renameConfig
			if tc.config != "" {
				body = tc.config
			}
			l := newRenameLab(t, body)
			if tc.setup != nil {
				tc.setup(l)
			}
			db := l.db()
			if _, err := db.GrantWindow(t.Context(), "g1", "alpha", "a", "send", time.Hour, "cli", "op"); err != nil {
				t.Fatal(err)
			}
			if err := db.RecordAccess(t.Context(), "alpha", "fp", "s"); err != nil {
				t.Fatal(err)
			}
			db.Close()
			before := l.snapshot()
			code, _, errOut := l.cli(append([]string{"token", "rename"}, tc.args...)...)
			if code != tc.code || !strings.Contains(errOut, tc.want) {
				t.Errorf("rename %v = %d %q, want %d containing %q", tc.args, code, errOut, tc.code, tc.want)
			}
			if after := l.snapshot(); after != before {
				t.Errorf("a refused rename changed the state:\nbefore: %s\nafter:  %s", before, after)
			}
		})
	}
}

func TestTokenRenameNeedsYesWhenTheAccessDiffers(t *testing.T) {
	cfg := strings.Replace(renameConfig, `"gamma": {"role": "dev"}`, `"gamma": {"role": "dev"}, "wide": {"role": "ops"}`, 1)
	l := newRenameLab(t, cfg)
	before := l.snapshot()

	code, _, errOut := l.cli("token", "rename", "alpha", "wide")
	if code != 2 || !strings.Contains(errOut, "access of alpha: role dev") || !strings.Contains(errOut, "access of wide: role ops") || !strings.Contains(errOut, "--yes") {
		t.Errorf("rename with other access and no --yes = %d %q, want 2 with both summaries", code, errOut)
	}
	if after := l.snapshot(); after != before {
		t.Errorf("the refusal changed the state")
	}
	if code, _, errOut := l.cli("token", "rename", "alpha", "wide", "--yes"); code != 0 {
		t.Errorf("rename with --yes = %d %q, want 0", code, errOut)
	}

	// The same access needs no flag.
	l = newRenameLab(t, renameConfig)
	if code, out, errOut := l.cli("token", "rename", "alpha", "beta"); code != 0 || out != "" || !strings.Contains(errOut, "renamed alpha to beta") || strings.Contains(errOut, "refused") {
		t.Errorf("rename with the same access = %d %q %q, want 0", code, out, errOut)
	}
}

func TestTokenRenameKeepsTheToken(t *testing.T) {
	l := newRenameLab(t, renameConfig)
	_, listBefore, _ := l.cli("token", "list")
	prefix := strings.Fields(strings.Split(listBefore, "\n")[1])[1]

	code, out, errOut := l.cli("token", "rename", "alpha", "beta", "--config", l.cfg)
	if code != 0 {
		t.Fatalf("rename = %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "the token is unchanged") || !strings.Contains(errOut, "bots.alpha") || !strings.Contains(errOut, "events.watch.bots") {
		t.Errorf("stderr = %q, want the note and the references that remain", errOut)
	}
	if strings.Contains(out+errOut, l.token["alpha"]) {
		t.Error("the token is in the output")
	}
	_, listAfter, _ := l.cli("token", "list")
	if !strings.Contains(listAfter, "beta") || strings.Contains(listAfter, "alpha") || !strings.Contains(listAfter, prefix) {
		t.Errorf("token list after = %q, want beta with prefix %s", listAfter, prefix)
	}

	// A9: the old token is now beta.
	db := l.db()
	authn := auth.New(auth.Options{Clients: db})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://x/hub", http.NoBody)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Authorization", "Bearer "+l.token["alpha"])
	if bot, err := authn.Authenticate(t.Context(), req); err != nil || bot != "beta" {
		t.Errorf("Authenticate(old token) = %q, %v; want beta", bot, err)
	}
	_, audit, _ := l.cli("audit", "--bot", "beta")
	if !strings.Contains(audit, "token_renamed") || !strings.Contains(audit, "from=alpha") {
		t.Errorf("audit --bot beta = %q, want token_renamed from=alpha", audit)
	}
}

func TestTokenRenameMovesGrantsAndEndsRequests(t *testing.T) {
	l := newRenameLab(t, renameConfig)
	db := l.db()
	ctx := t.Context()
	if _, err := db.GrantWindow(ctx, "g1", "alpha", "a", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	req := store.UnlockRequest{ID: "r1", Code: "ABC234", Bot: "alpha", Server: "b", Tool: "send", Minutes: 30, ExpiresAt: time.Now().Add(time.Hour)}
	if _, _, err := db.CreateRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, _, errOut := l.cli("token", "rename", "alpha", "beta"); code != 0 {
		t.Fatalf("rename = %d: %s", code, errOut)
	}
	db = l.db()
	if _, ok, _ := windowUntil(ctx, db, "beta", "a", "send"); !ok {
		t.Error("the grant does not hold for beta")
	}
	got, err := db.GetRequest(ctx, "r1")
	if err != nil || got.State != store.StateExpired {
		t.Fatalf("request = %+v, %v; want it expired", got, err)
	}
	// A late approval (approk callback, password page) of the old request
	// grants nothing, to neither name.
	_, _ = db.Decide(ctx, store.Decision{RequestID: "r1", Grant: true, Duration: time.Hour, Via: "approk", Actor: "approk"})
	for _, bot := range []string{"alpha", "beta"} {
		if _, ok, _ := windowUntil(ctx, db, bot, "b", "send"); ok {
			t.Errorf("a late approval of the expired request granted %s a window", bot)
		}
	}
}

func TestTokenCreateEndsStrayRowsOfThatName(t *testing.T) {
	l := newRenameLab(t, renameConfig)
	db := l.db()
	ctx := t.Context()
	// A run wrote rows for a name during a rename, before it was a bot.
	if _, err := db.GrantWindow(ctx, "g-stray", "late", "a", "send", time.Hour, "cli", "op"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, _, errOut := l.cli("token", "create", "late"); code != 0 {
		t.Fatal(errOut)
	}
	db = l.db()
	if _, ok, _ := windowUntil(ctx, db, "late", "a", "send"); ok {
		t.Error("a new bot inherited a stray grant")
	}
}

func TestTokenUsageListsRename(t *testing.T) {
	l := newRenameLab(t, renameConfig)
	if code, _, errOut := l.cli("token"); code != 2 || !strings.Contains(errOut, "mcportal token rename OLD NEW") {
		t.Errorf("token without arguments = %d %q, want the usage with rename", code, errOut)
	}
}

// windowUntil returns the end of the bot's active time window for tool.
func windowUntil(ctx context.Context, s *store.Store, bot, server, tool string) (time.Time, bool, error) {
	grants, err := s.ActiveWindows(ctx, bot, server, tool)
	if err != nil || len(grants) == 0 {
		return time.Time{}, false, err
	}
	return grants[len(grants)-1].ExpiresAt, true, nil // sorted by their end
}
