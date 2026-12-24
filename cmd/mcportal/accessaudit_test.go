package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
)

// auditCfg is a config with the servers a, b, c and the bots in bots.
func auditCfg(t *testing.T, roles, bots string) *config.Config {
	t.Helper()
	body := `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"command": "x"}},
		"roles": ` + roles + `, "bots": ` + bots + `}`
	cfg, err := config.Load(t.Context(), writeConfig(t, body), os.LookupEnv)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

const auditRoles = `{"dev": {"servers": {"allow": ["a", "b"]}, "labels": {"team": "red"}}, "ops": {"servers": {"allow": ["a", "c"]}}}`

func auditStore(t *testing.T, bots ...string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"), clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, b := range bots {
		if err := db.CreateClient(t.Context(), b, "hash-"+b, "mcp_"+b, "test"); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func accessEntries(t *testing.T, db *store.Store, bot string) []store.AuditEntry {
	t.Helper()
	all, err := db.ListAudit(t.Context(), 200, bot)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.AuditEntry
	for _, e := range all {
		if e.Event == "access_changed" {
			out = append(out, e)
		}
	}
	return out
}

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestReconcileAccessWritesAChangeOnce(t *testing.T) {
	db := auditStore(t, "gary")
	log := discardLog()
	dev := auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`)

	// B7: the first start only records the starting point.
	reconcileAccess(t.Context(), log, dev, db)
	if got := accessEntries(t, db, "gary"); len(got) != 0 {
		t.Fatalf("the first start wrote %+v, want no entry", got)
	}
	if states, _ := db.AccessStates(t.Context()); states["gary"].Fingerprint == "" {
		t.Fatal("the first start recorded no starting point")
	}

	// Nothing changed: no entry, also not at the next check.
	reconcileAccess(t.Context(), log, dev, db)
	if got := accessEntries(t, db, "gary"); len(got) != 0 {
		t.Errorf("an unchanged config wrote %+v", got)
	}

	// B1: the role changes: exactly one entry with both role names.
	ops := auditCfg(t, auditRoles, `{"gary": {"role": "ops"}}`)
	reconcileAccess(t.Context(), log, ops, db)
	reconcileAccess(t.Context(), log, ops, db)
	got := accessEntries(t, db, "gary")
	if len(got) != 1 || got[0].Actor != "config" || got[0].Bot != "gary" || !strings.HasPrefix(got[0].Detail, "role dev -> ops") {
		t.Fatalf("entries = %+v, want one access_changed by config with role dev -> ops", got)
	}
	if !strings.Contains(got[0].Detail, "servers +c -b") {
		t.Errorf("detail = %q, want the servers +c -b", got[0].Detail)
	}
}

func TestReconcileAccessNamesLabelKeysNeverValues(t *testing.T) {
	db := auditStore(t, "gary")
	before := auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`)
	reconcileAccess(t.Context(), discardLog(), before, db)
	after := auditCfg(t, strings.Replace(auditRoles, `"red"`, `"hunter2-secret"`, 1), `{"gary": {"role": "dev"}}`)
	reconcileAccess(t.Context(), discardLog(), after, db)
	got := accessEntries(t, db, "gary")
	if len(got) != 1 || got[0].Detail != "labels changed: team" {
		t.Fatalf("entries = %+v, want one entry naming only the key team", got)
	}
	all, _ := db.ListAudit(t.Context(), 200, "")
	states, _ := db.AccessStates(t.Context())
	parts := []string{states["gary"].Summary}
	for _, e := range all {
		parts = append(parts, e.Detail, e.Event, e.Actor, e.Server, e.Tool)
	}
	dump := strings.Join(parts, " ")
	if strings.Contains(dump, "hunter2-secret") || strings.Contains(dump, "red\"") {
		t.Errorf("a label value is in the audit or the access record: %s", dump)
	}
}

// B3: a change that does not touch what the bot may use is not an entry.
func TestReconcileAccessIgnoresOtherChanges(t *testing.T) {
	db := auditStore(t, "gary")
	before := auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`)
	reconcileAccess(t.Context(), discardLog(), before, db)

	body := `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"command": "changed", "args": ["1"]}},
		"roles": ` + auditRoles + `, "bots": {"gary": {"role": "dev"}}}`
	cfg, err := config.Load(t.Context(), writeConfig(t, body), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	reconcileAccess(t.Context(), discardLog(), cfg, db)
	if got := accessEntries(t, db, "gary"); len(got) != 0 {
		t.Errorf("a change of a server that gary may not use wrote %+v", got)
	}
}

// B5: an entry that widens (servers.allow) is an error and the bot has no
// servers; the loss is an entry.
func TestReconcileAccessRecordsAnErrorState(t *testing.T) {
	db := auditStore(t, "gary")
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`), db)
	broken := auditCfg(t, auditRoles, `{"gary": {"role": "dev", "servers": {"allow": ["c"]}}}`)
	if v := broken.Access.View("gary"); v.Error == "" {
		t.Fatalf("View(gary) = %+v, want an error: an entry must not allow servers", v)
	}
	reconcileAccess(t.Context(), discardLog(), broken, db)
	got := accessEntries(t, db, "gary")
	if len(got) != 1 || !strings.Contains(got[0].Detail, "state ok -> error") || !strings.Contains(got[0].Detail, "servers -a,b") {
		t.Fatalf("entries = %+v, want state ok -> error with the servers lost", got)
	}
	if strings.Contains(got[0].Detail, "allow") {
		t.Errorf("detail %q holds the text of the error", got[0].Detail)
	}
}

// B6: the config changed while MCPortal was stopped.
func TestReconcileAccessAfterARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	open := func() *store.Store {
		db, err := store.Open(t.Context(), dir, clock.Real())
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	if err := db.CreateClient(t.Context(), "gary", "h", "p", "test"); err != nil {
		t.Fatal(err)
	}
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`), db)
	db.Close()
	db = open()
	defer db.Close()
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "ops"}}`), db)
	if got := accessEntries(t, db, "gary"); len(got) != 1 {
		t.Errorf("entries after the restart = %+v, want one", got)
	}
}

// B8: a revoked bot loses its record; a bot of the same name starts new.
func TestReconcileAccessDropsRevokedBots(t *testing.T) {
	db := auditStore(t, "gary", "cody")
	cfg := auditCfg(t, auditRoles, `{"gary": {"role": "dev"}, "cody": {"role": "dev"}}`)
	reconcileAccess(t.Context(), discardLog(), cfg, db)
	if err := db.RevokeClient(t.Context(), "cody", "test"); err != nil {
		t.Fatal(err)
	}
	reconcileAccess(t.Context(), discardLog(), cfg, db)
	states, _ := db.AccessStates(t.Context())
	if _, ok := states["cody"]; ok || states["gary"].Fingerprint == "" {
		t.Errorf("states = %+v, want gary only", states)
	}
	// A new bot cody with another role starts without an entry.
	if err := db.CreateClient(t.Context(), "cody", "h2", "p2", "test"); err != nil {
		t.Fatal(err)
	}
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "dev"}, "cody": {"role": "ops"}}`), db)
	if got := accessEntries(t, db, "cody"); len(got) != 0 {
		t.Errorf("a re-created bot got %+v", got)
	}
}

type failingLedger struct {
	*store.Store
	fail bool
}

func (f *failingLedger) ChangeAccess(ctx context.Context, bot, fp, summary, detail string) error {
	if f.fail {
		return errors.New("audit is down")
	}
	return f.Store.ChangeAccess(ctx, bot, fp, summary, detail)
}

// B9: a failing audit does not stop anything; the next check writes the entry.
func TestReconcileAccessRetriesAFailedEntry(t *testing.T) {
	db := auditStore(t, "gary")
	l := &failingLedger{Store: db}
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "dev"}}`), l)
	ops := auditCfg(t, auditRoles, `{"gary": {"role": "ops"}}`)
	var logged bytes.Buffer
	l.fail = true
	reconcileAccess(t.Context(), slog.New(slog.NewTextHandler(&logged, nil)), ops, l)
	if got := accessEntries(t, db, "gary"); len(got) != 0 {
		t.Fatalf("entries = %+v while the audit was down", got)
	}
	if !strings.Contains(logged.String(), "level=ERROR") || !strings.Contains(logged.String(), "retried") {
		t.Errorf("log = %q, want an error", logged.String())
	}
	l.fail = false
	reconcileAccess(t.Context(), discardLog(), ops, l)
	if got := accessEntries(t, db, "gary"); len(got) != 1 || !strings.HasPrefix(got[0].Detail, "role dev -> ops") {
		t.Errorf("entries after the retry = %+v, want one", got)
	}
}

// B10: one entry for each bot that is affected.
func TestReconcileAccessOneEntryPerBot(t *testing.T) {
	db := auditStore(t, "gary", "cody", "hiwy")
	bots := `{"gary": {"role": "dev"}, "cody": {"role": "dev"}, "hiwy": {"role": "dev"}}`
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, bots), db)
	reconcileAccess(t.Context(), discardLog(), auditCfg(t, auditRoles, `{"gary": {"role": "ops"}, "cody": {"role": "ops"}, "hiwy": {"role": "dev"}}`), db)
	for bot, want := range map[string]int{"gary": 1, "cody": 1, "hiwy": 0} {
		if got := accessEntries(t, db, bot); len(got) != want {
			t.Errorf("entries of %s = %+v, want %d", bot, got, want)
		}
	}
}

// B11: a long change is cut to 500 bytes.
func TestReconcileAccessCutsALongDetail(t *testing.T) {
	db := auditStore(t, "gary")
	var servers, allow []string
	for i := range 60 {
		name := "server-with-a-rather-long-name-" + strings.Repeat("x", 10) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		servers = append(servers, `"`+name+`": {"command": "x"}`)
		allow = append(allow, `"`+name+`"`)
	}
	build := func(allowList string) *config.Config {
		body := `{"mcpServers": {` + strings.Join(servers, ",") + `}, "roles": {"big": {"servers": {"allow": [` + allowList + `]}}, "none": {"servers": {"allow": ["nothing"]}}}, "bots": {"gary": {"role": "` + map[bool]string{true: "big", false: "none"}[allowList != ""] + `"}}}`
		cfg, err := config.Load(t.Context(), writeConfig(t, body), os.LookupEnv)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	reconcileAccess(t.Context(), discardLog(), build(""), db)
	reconcileAccess(t.Context(), discardLog(), build(strings.Join(allow, ",")), db)
	got := accessEntries(t, db, "gary")
	if len(got) != 1 || len(got[0].Detail) > 500 || !strings.Contains(got[0].Detail, "... (+") {
		t.Fatalf("entries = %d, detail has %d bytes: %q", len(got), len(got[0].Detail), got[0].Detail)
	}
}

// Hot reload: a changed role is audited by the running server, no token
// changes, an invalid reload writes nothing, and a start without a change
// writes no entry (SPEC 12.3c).
func TestAccessAuditOnServeReload(t *testing.T) {
	body := func(role string) string {
		return `{"mcpServers": {"a": {"command": "x"}, "b": {"command": "x"}, "c": {"command": "x"}},
			"roles": ` + auditRoles + `, "bots": {"test-bot": {"role": "` + role + `"}}}`
	}
	path := writeConfig(t, body("dev"))
	_, _, _ = startServe(t, path)
	data := testData(t)
	cli := func(args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(t.Context(), args, strings.NewReader(""), &out, &errOut, func(k string) string { return map[string]string{"MCPORTAL_DATA": data}[k] }); code != 0 {
			t.Fatalf("%v = %d: %s", args, code, errOut.String())
		}
		return out.String()
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if cond() {
				return
			}
		}
		t.Fatalf("timeout: %s", what)
	}
	listBefore := cli("token", "list")
	if strings.Contains(cli("audit", "--bot", "test-bot"), "access_changed") {
		t.Fatal("the first start wrote access_changed")
	}

	// An invalid config is refused by the reload and writes nothing.
	if err := os.WriteFile(path, []byte(`{"mcpServers": `), 0o600); err != nil {
		t.Fatal(err)
	}
	waitLog(t, "config reload failed")
	if strings.Contains(cli("audit", "--bot", "test-bot"), "access_changed") {
		t.Fatal("an invalid reload wrote access_changed")
	}

	if err := os.WriteFile(path, []byte(body("ops")), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor("access_changed in the audit", func() bool { return strings.Contains(cli("audit", "--bot", "test-bot"), "access_changed") })
	audit := cli("audit", "--bot", "test-bot")
	if !strings.Contains(audit, "role dev -> ops") || strings.Count(audit, "access_changed") != 1 {
		t.Errorf("audit = %q, want one access_changed with role dev -> ops", audit)
	}
	if got := cli("token", "list"); got != listBefore {
		t.Errorf("token list changed:\n%s\n%s", listBefore, got)
	}
}
