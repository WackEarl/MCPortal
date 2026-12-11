package provision

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

const testPassword = "correct horse battery staple"

type env struct {
	db    *store.Store
	clock *clock.Fake
	logs  *bytes.Buffer
	log   *slog.Logger
}

func newEnv(t *testing.T) *env {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC))
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), clk)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() { db.Close() })
	logs := &bytes.Buffer{}
	// Debug: the most verbose level must not leak either.
	return &env{db: db, clock: clk, logs: logs, log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
}

func (e *env) run(t *testing.T, opts Options) error {
	t.Helper()
	return Run(t.Context(), e.log, e.db, opts)
}

// state is everything provisioning can change.
type state struct {
	Operator store.Operator
	HasOp    bool
	Clients  []store.Client
	Audit    int
}

func (e *env) state(t *testing.T) state {
	t.Helper()
	var s state
	op, err := e.db.GetOperator(t.Context())
	switch {
	case err == nil:
		s.Operator, s.HasOp = op, true
	case !errors.Is(err, store.ErrNotFound):
		t.Fatalf("GetOperator() error = %v", err)
	}
	if s.Clients, err = e.db.ListClients(t.Context()); err != nil {
		t.Fatalf("ListClients() error = %v", err)
	}
	audit, err := e.db.ListAudit(t.Context(), 1000, "")
	if err != nil {
		t.Fatalf("ListAudit() error = %v", err)
	}
	s.Audit = len(audit)
	return s
}

func newToken(t *testing.T) string {
	t.Helper()
	token, _, _ := auth.NewToken()
	return token
}

func botFile(t *testing.T, name, token string) config.ProvisionBot {
	t.Helper()
	return config.ProvisionBot{Name: name, TokenFile: writeFile(t, token+"\n", 0o600)}
}

func TestRunOperatorPassword(t *testing.T) {
	e := newEnv(t)
	opts := Options{OperatorPasswordFile: writeFile(t, testPassword+"\n", 0o600)}
	if err := e.run(t, opts); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	op, err := e.db.GetOperator(t.Context())
	if err != nil {
		t.Fatalf("GetOperator() after Run() error = %v", err)
	}
	if !auth.CheckPassword(op.PasswordHash, testPassword) {
		t.Error("the stored hash does not match the password of the file (a trailing newline must not be part of it)")
	}
	if !strings.Contains(e.logs.String(), "operator password set from file") {
		t.Errorf("logs do not say that the password was set:\n%s", e.logs)
	}
}

// Regression: the second start must find the password and leave it alone,
// and a different file value must not overwrite it (no rotation).
func TestRunOperatorPasswordIsIdempotentAndNeverOverwrites(t *testing.T) {
	e := newEnv(t)
	opts := Options{OperatorPasswordFile: writeFile(t, testPassword, 0o600)}
	if err := e.run(t, opts); err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	first := e.state(t)

	e.clock.Advance(time.Hour)
	e.logs.Reset()
	if err := e.run(t, opts); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if diff := cmp.Diff(first, e.state(t)); diff != "" {
		t.Errorf("state after the second Run() differs (-first +second):\n%s", diff)
	}
	if !strings.Contains(e.logs.String(), "operator password already set, skipping") {
		t.Errorf("second Run() did not log that the password is set:\n%s", e.logs)
	}

	other := "a completely different password"
	if err := e.run(t, Options{OperatorPasswordFile: writeFile(t, other, 0o600)}); err != nil {
		t.Fatalf("Run() with another password error = %v", err)
	}
	if diff := cmp.Diff(first, e.state(t)); diff != "" {
		t.Errorf("a different password in the file changed the state (-first +now):\n%s", diff)
	}
}

func TestRunDoesNotTouchAPasswordSetByTheOperator(t *testing.T) {
	e := newEnv(t)
	hash, err := auth.HashPassword("set by hand with mcportal passwd")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetPassword(t.Context(), hash, "cli"); err != nil {
		t.Fatal(err)
	}
	before := e.state(t)
	if err := e.run(t, Options{OperatorPasswordFile: writeFile(t, testPassword, 0o600)}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if diff := cmp.Diff(before, e.state(t)); diff != "" {
		t.Errorf("Run() changed the operator (-before +after):\n%s", diff)
	}
}

func TestRunBots(t *testing.T) {
	e := newEnv(t)
	alpha, beta := newToken(t), newToken(t)
	opts := Options{Bots: []config.ProvisionBot{botFile(t, "alpha", alpha), botFile(t, "beta", beta)}}
	if err := e.run(t, opts); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	st := e.state(t)
	if len(st.Clients) != 2 || st.Clients[0].Name != "alpha" || st.Clients[1].Name != "beta" {
		t.Fatalf("clients after Run() = %+v, want alpha and beta", st.Clients)
	}
	for name, token := range map[string]string{"alpha": alpha, "beta": beta} {
		hash, prefix := mustParse(t, token)
		found, err := e.db.ClientsByPrefix(t.Context(), prefix)
		if err != nil || len(found) != 1 || found[0].Name != name || found[0].TokenHash != hash {
			t.Errorf("ClientsByPrefix(%s) = %+v, %v, want the bot with the hash of its token", name, found, err)
		}
	}
	if st.Audit != 2 {
		t.Errorf("audit entries = %d, want 2 (one per created bot)", st.Audit)
	}

	// Run twice: same state, nothing new in the audit log.
	e.clock.Advance(time.Hour)
	e.logs.Reset()
	if err := e.run(t, opts); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	if diff := cmp.Diff(st, e.state(t)); diff != "" {
		t.Errorf("state after the second Run() differs (-first +second):\n%s", diff)
	}
	if got := strings.Count(e.logs.String(), "bot already exists, skipping"); got != 2 {
		t.Errorf("second Run() logged %d skips, want 2:\n%s", got, e.logs)
	}
}

func TestRunNeverChangesAnExistingBot(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, e *env, bot string)
		wantLog string
	}{
		{
			name: "active bot with another token",
			prepare: func(t *testing.T, e *env, bot string) {
				t.Helper()
				_, hash, prefix := auth.NewToken()
				if err := e.db.CreateClient(t.Context(), bot, hash, prefix, "cli"); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "another token than its file",
		},
		{
			name: "revoked bot stays revoked",
			prepare: func(t *testing.T, e *env, bot string) {
				t.Helper()
				_, hash, prefix := auth.NewToken()
				if err := e.db.CreateClient(t.Context(), bot, hash, prefix, "cli"); err != nil {
					t.Fatal(err)
				}
				if err := e.db.RevokeClient(t.Context(), bot, "cli"); err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "is revoked",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Helper()
			e := newEnv(t)
			tt.prepare(t, e, "alpha")
			before := e.state(t)
			if err := e.run(t, Options{Bots: []config.ProvisionBot{botFile(t, "alpha", newToken(t))}}); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if diff := cmp.Diff(before, e.state(t)); diff != "" {
				t.Errorf("Run() changed an existing bot (-before +after):\n%s", diff)
			}
			if !strings.Contains(e.logs.String(), tt.wantLog) || !strings.Contains(e.logs.String(), "level=WARN") {
				t.Errorf("Run() logs do not warn with %q:\n%s", tt.wantLog, e.logs)
			}
		})
	}
}

func TestRunRejectsUnusableFilesAndCreatesNothing(t *testing.T) {
	validToken := newToken(t)
	tests := []struct {
		name    string
		opts    func(t *testing.T) Options
		wantErr error
		wantIn  string
	}{
		{
			name: "empty token file",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{Bots: []config.ProvisionBot{botFile(t, "good", validToken), botFile(t, "bad", "")}}
			},
			wantErr: ErrEmptySecret, wantIn: "provision.bots.bad.tokenFile",
		},
		{
			name: "whitespace-only password file",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{OperatorPasswordFile: writeFile(t, "   \n", 0o600), Bots: []config.ProvisionBot{botFile(t, "good", validToken)}}
			},
			wantErr: ErrEmptySecret, wantIn: "MCPORTAL_OPERATOR_PASSWORD_FILE",
		},
		{
			name: "missing token file",
			opts: func(t *testing.T) Options {
				t.Helper()
				missing := config.ProvisionBot{Name: "bad", TokenFile: filepath.Join(t.TempDir(), "none")}
				return Options{Bots: []config.ProvisionBot{botFile(t, "good", validToken), missing}}
			},
			wantErr: fs.ErrNotExist, wantIn: "provision.bots.bad.tokenFile",
		},
		{
			name: "missing password file",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{OperatorPasswordFile: filepath.Join(t.TempDir(), "none")}
			},
			wantErr: fs.ErrNotExist, wantIn: "MCPORTAL_OPERATOR_PASSWORD_FILE",
		},
		{
			name: "password too short",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{OperatorPasswordFile: writeFile(t, "short", 0o600)}
			},
			wantErr: auth.ErrWeakPassword, wantIn: "MCPORTAL_OPERATOR_PASSWORD_FILE",
		},
		{
			name: "token with the wrong format",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{Bots: []config.ProvisionBot{botFile(t, "bad", "not-a-token-at-all")}}
			},
			wantErr: auth.ErrBadTokenFormat, wantIn: "provision.bots.bad.tokenFile",
		},
		{
			name: "the same token for two bots",
			opts: func(t *testing.T) Options {
				t.Helper()
				return Options{Bots: []config.ProvisionBot{botFile(t, "one", validToken), botFile(t, "two", validToken)}}
			},
			wantIn: "provision.bots.two.tokenFile: the token is the same as the one of bot \"one\"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Helper()
			e := newEnv(t)
			err := e.run(t, tt.opts(t))
			if err == nil {
				t.Fatalf("Run(%s) error = nil, want an error", tt.name)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Run(%s) error = %v, want %v", tt.name, err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantIn) {
				t.Errorf("Run(%s) error = %q, want it to name %q", tt.name, err, tt.wantIn)
			}
			if diff := cmp.Diff(state{}, e.state(t), cmp.Comparer(func(a, b store.Operator) bool { return a == b })); diff != "" {
				t.Errorf("Run(%s) created something although a file is unusable (-want +got):\n%s", tt.name, diff)
			}
		})
	}
}

func TestRunReportsEveryProblemAtOnce(t *testing.T) {
	e := newEnv(t)
	err := e.run(t, Options{
		OperatorPasswordFile: writeFile(t, "", 0o600),
		Bots:                 []config.ProvisionBot{botFile(t, "a", ""), botFile(t, "b", "nope")},
	})
	if err == nil {
		t.Fatal("Run() error = nil")
	}
	for _, want := range []string{"MCPORTAL_OPERATOR_PASSWORD_FILE", "provision.bots.a.tokenFile", "provision.bots.b.tokenFile"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run() error = %q, want it to name %q", err, want)
		}
	}
}

func TestRunWithNothingToDo(t *testing.T) {
	e := newEnv(t)
	before := e.state(t)
	if err := e.run(t, Options{}); err != nil {
		t.Fatalf("Run(Options{}) error = %v", err)
	}
	if diff := cmp.Diff(before, e.state(t), cmp.Comparer(func(a, b store.Operator) bool { return a == b })); diff != "" {
		t.Errorf("Run(Options{}) changed the state:\n%s", diff)
	}
	if !(Options{}).Empty() || (Options{OperatorPasswordFile: "/x"}).Empty() {
		t.Error("Options.Empty() is wrong")
	}
}

func TestCheck(t *testing.T) {
	good := writeFile(t, newToken(t), 0o600)
	open := writeFile(t, newToken(t), 0o644)
	warnings, problems := Check(Options{
		OperatorPasswordFile: writeFile(t, testPassword, 0o600),
		Bots: []config.ProvisionBot{
			{Name: "good", TokenFile: good},
			{Name: "open", TokenFile: open},
			{Name: "missing", TokenFile: filepath.Join(t.TempDir(), "none")},
		},
	})
	if len(problems) != 1 || !errors.Is(problems[0], fs.ErrNotExist) || !strings.Contains(problems[0].Error(), "provision.bots.missing.tokenFile") {
		t.Errorf("Check() problems = %v, want one for the missing file", problems)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "provision.bots.open.tokenFile") || !strings.Contains(warnings[0], "readable by every user") {
		t.Errorf("Check() warnings = %v, want one for the readable file", warnings)
	}
}

// The secret values, and the part of a token that is stored in clear, must
// not appear in the logs or in an error, whatever happens.
func TestSecretsNeverAppearInLogsOrErrors(t *testing.T) {
	e := newEnv(t)
	token := newToken(t)
	_, prefix := mustParse(t, token)
	revoked := newToken(t)
	other := newToken(t)
	_, staleHash, stalePrefix := auth.NewToken() // an existing bot with another token than its file
	if err := e.db.CreateClient(t.Context(), "stale", staleHash, stalePrefix, "cli"); err != nil {
		t.Fatal(err)
	}
	secrets := []string{testPassword, token, prefix, revoked, other}
	readable := config.ProvisionBot{Name: "open", TokenFile: writeFile(t, other+"\n", 0o644)}

	var all strings.Builder
	runOnce := func(opts Options) {
		t.Helper()
		if err := e.run(t, opts); err != nil {
			all.WriteString(err.Error())
		}
		warnings, problems := Check(opts)
		all.WriteString(strings.Join(warnings, "\n"))
		for _, p := range problems {
			all.WriteString(p.Error())
		}
	}
	good := Options{
		OperatorPasswordFile: writeFile(t, testPassword+"\n", 0o644),
		Bots:                 []config.ProvisionBot{botFile(t, "alpha", token), readable, botFile(t, "stale", revoked)},
	}
	runOnce(good) // creates
	runOnce(good) // skips
	if err := e.db.RevokeClient(t.Context(), "alpha", "cli"); err != nil {
		t.Fatal(err)
	}
	runOnce(good) // warns about the revoked bot
	runOnce(Options{Bots: []config.ProvisionBot{botFile(t, "alpha", token+"x"), {Name: "m", TokenFile: "/no/such/file"}}})
	runOnce(Options{OperatorPasswordFile: writeFile(t, "short", 0o600)})

	if !strings.Contains(e.logs.String(), "level=WARN") || !strings.Contains(e.logs.String(), "level=INFO") {
		t.Fatalf("the scenario logged no INFO and WARN lines, the test proves nothing:\n%s", e.logs)
	}
	for _, s := range secrets {
		if strings.Contains(e.logs.String(), s) {
			t.Errorf("the logs contain the secret %q:\n%s", s[:6]+"…", e.logs)
		}
		if strings.Contains(all.String(), s) {
			t.Errorf("an error or warning contains the secret %q:\n%s", s[:6]+"…", all.String())
		}
	}
}

func mustParse(t *testing.T, token string) (hash, prefix string) {
	t.Helper()
	hash, prefix, err := auth.ParseToken(token)
	if err != nil {
		t.Fatalf("ParseToken() error = %v", err)
	}
	return hash, prefix
}

func TestRunStopsOnACancelledContext(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := Run(ctx, e.log, e.db, Options{Bots: []config.ProvisionBot{botFile(t, "alpha", newToken(t))}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run() with a cancelled context error = %v, want context.Canceled", err)
	}
}
