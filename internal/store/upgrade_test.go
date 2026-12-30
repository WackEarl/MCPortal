package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/clock"
)

// oldData is what an installation of an older version has stored. Each entry
// uses only the columns that exist at that schema version.
var oldData = map[int][]string{
	1: {
		`INSERT INTO tool_snapshots (server, start_hash, tools, updated_at) VALUES ('mail', 'h1', x'5b5d', 1000)`,
	},
	2: {
		`INSERT INTO unlock_requests (id, code, bot, server, tool, arg_hash, minutes, state, created_at, expires_at, decided_at, decided_via, approk_run_id, approval_url)
		 VALUES ('r-pending', 'ABC234', 'alpha', 'mail', 'send', 'h', 30, 'pending', %[1]d, %[2]d, 0, '', 'run-pending', 'https://a.example/approvals/1')`,
		`INSERT INTO unlock_requests (id, code, bot, server, minutes, state, created_at, expires_at, decided_at, decided_via, approk_run_id)
		 VALUES ('r-granted', 'DEF567', 'beta', 'mail', 15, 'granted', %[1]d, %[2]d, %[1]d, 'password', 'run-granted')`,
		`INSERT INTO unlock_requests (id, code, bot, server, minutes, state, created_at, expires_at, decided_at, decided_via)
		 VALUES ('r-denied', 'GHJ789', 'gamma', 'mail', 15, 'denied', %[1]d, %[2]d, %[1]d, 'cli')`,
		`INSERT INTO grants (id, kind, bot, server, created_at, expires_at, request_id, via) VALUES ('g1', 'window', 'beta', 'mail', %[1]d, %[2]d, 'r-granted', 'password')`,
		`INSERT INTO approk_deliveries (id, received_at) VALUES ('delivery-1', %[1]d)`,
		`INSERT INTO audit (at, actor, event, bot, server) VALUES (%[1]d, 'op', 'granted_via_password', 'beta', 'mail')`,
	},
	3: {
		`INSERT INTO clients (name, token_hash, prefix, created_at) VALUES ('alpha', 'hash-alpha', 'pre1', %[1]d)`,
		`INSERT INTO clients (name, token_hash, prefix, created_at, disabled) VALUES ('old', 'hash-old', 'pre2', %[1]d, 1)`,
	},
	4: {
		`INSERT INTO operator (id, password_hash, changed_at) VALUES (1, 'argon-hash', %[1]d)`,
		`INSERT INTO sessions (token_hash, csrf, created_at, last_seen_at, auth_at) VALUES ('s1', 'c1', %[1]d, %[1]d, %[1]d)`,
	},
}

// oldDatabase creates the database file of an installation that stopped at
// schema version v, with the data its version could hold.
func oldDatabase(t *testing.T, dir string, v int, now time.Time) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, FileName)+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version INTEGER NOT NULL PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version > v {
			break
		}
		if _, err := db.Exec(m.sql); err != nil {
			t.Fatalf("migration %s: %v", m.name, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.version, now.Unix()); err != nil {
			t.Fatal(err)
		}
		for _, q := range oldData[m.version] {
			if _, err := db.Exec(sprintfTimes(q, now)); err != nil {
				t.Fatalf("data of version %d: %v\n%s", m.version, err, q)
			}
		}
	}
}

func sprintfTimes(q string, now time.Time) string {
	return strings.NewReplacer(
		"%[1]d", strconv.FormatInt(now.UnixMilli(), 10),
		"%[2]d", strconv.FormatInt(now.Add(10*time.Minute).UnixMilli(), 10),
	).Replace(q)
}

// An installation from any earlier schema version opens, keeps all its data
// and ends at the current schema.
func TestUpgradeFromEveryEarlierVersion(t *testing.T) {
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	latest := migs[len(migs)-1].version
	for v := 1; v < latest; v++ {
		t.Run("from "+strconv.Itoa(v), func(t *testing.T) {
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			dir := filepath.Join(t.TempDir(), "data")
			oldDatabase(t, dir, v, now)
			clk := clock.NewFake(now)
			s, err := Open(t.Context(), dir, clk)
			if err != nil {
				t.Fatalf("Open(old database) error = %v", err)
			}
			defer s.Close()
			ctx := t.Context()
			if got, err := schemaVersion(ctx, s); err != nil || got != latest {
				t.Fatalf("schemaVersion() = %d, %v, want %d", got, err, latest)
			}
			if v >= 2 {
				r, err := s.GetRequest(ctx, "r-pending")
				if err != nil || r.State != StatePending || r.RunID != "run-pending" || r.Bot != "alpha" || r.Minutes != 30 || r.Reason != "" {
					t.Errorf("pending request after the upgrade = %+v, %v", r, err)
				}
				// The time window of that version had no tool; it ends with the
				// upgrade (TestUpgradeEndsWindowsWithoutATool).
				if gr, err := s.ListGrants(ctx); err != nil || len(gr) != 0 {
					t.Errorf("grants after the upgrade = %+v, %v, want the window without a tool gone", gr, err)
				}
				if known, err := s.DeliveryKnown(ctx, "delivery-1"); err != nil || !known {
					t.Errorf("DeliveryKnown() after the upgrade = %v, %v, want true", known, err)
				}
			}
			if v >= 3 {
				if n, err := s.CountActiveClients(ctx); err != nil || n != 1 {
					t.Errorf("CountActiveClients() after the upgrade = %d, %v, want 1 (the disabled one does not count)", n, err)
				}
			}
			if v >= 4 {
				if _, err := s.GetOperator(ctx); err != nil {
					t.Errorf("operator after the upgrade: %v", err)
				}
			}
			// The upgraded database works: new requests, decisions and the
			// trigger of version 4.
			if _, _, err := s.CreateRequest(ctx, newReq("r-new", "delta", "mail", 30, clk.Now())); err != nil {
				t.Errorf("CreateRequest() after the upgrade: %v", err)
			}
			// Reopening changes nothing.
			s.Close()
			s2, err := Open(t.Context(), dir, clk)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer s2.Close()
			if got, _ := schemaVersion(ctx, s2); got != latest {
				t.Errorf("schemaVersion() after reopening = %d, want %d", got, latest)
			}
		})
	}
}

// A time window written before windows were bound to a tool covered every
// locked tool of its server. The upgrade ends it (kept, it would widen what the
// operator approved for one tool; narrowed, it would be a guess) and says so in
// the audit log; windows and single-call grants that name a tool stay, and so
// do requests that can still be granted. An open request for minutes without a
// tool can no longer be granted, so it ends and its run is cancelled.
func TestUpgradeEndsWindowsWithoutATool(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "data")
	oldDatabase(t, dir, 5, now)
	farFuture := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		// Windows: one without a tool that is still running, one with a tool.
		`INSERT INTO grants (id, kind, bot, server, tool, created_at, expires_at, request_id, via) VALUES ('g-legacy', 'window', 'legacy-bot', 'mail', '', 1000, ` + strconv.FormatInt(farFuture, 10) + `, 'r-old', 'approk')`,
		`INSERT INTO grants (id, kind, bot, server, tool, created_at, expires_at, request_id, via) VALUES ('g-window', 'window', 'tool-bot', 'mail', 'send', 1000, ` + strconv.FormatInt(farFuture, 10) + `, 'r-new', 'approk')`,
		`INSERT INTO grants (id, kind, bot, server, tool, arg_hash, created_at, expires_at, request_id, via) VALUES ('g-once', 'once', 'once-bot', 'mail', 'send', 'h', 1000, ` + strconv.FormatInt(farFuture, 10) + `, 'r-once', 'approk')`,
		// Open requests: for minutes without a tool, and for a call.
		`INSERT INTO unlock_requests (id, code, bot, server, tool, minutes, state, created_at, expires_at, approk_run_id) VALUES ('r-notool', 'KLM234', 'delta', 'mail', '', 20, 'pending', 1000, ` + strconv.FormatInt(farFuture, 10) + `, 'run-notool')`,
		`INSERT INTO unlock_requests (id, code, bot, server, tool, arg_hash, minutes, state, created_at, expires_at) VALUES ('r-call', 'NPQ567', 'epsilon', 'mail', 'send', 'h', 0, 'pending', 1000, ` + strconv.FormatInt(farFuture, 10) + `)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	raw.Close()

	s, err := Open(t.Context(), dir, clock.NewFake(now))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.Close()
	ctx := t.Context()

	grants, err := s.ListGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range grants {
		ids = append(ids, g.ID)
	}
	slices.Sort(ids)
	if want := []string{"g-once", "g-window"}; !slices.Equal(ids, want) {
		t.Errorf("grants after the upgrade = %v, want %v: only the window without a tool ends", ids, want)
	}
	// The fake clock is in the past, so only ask the database, not the clock,
	// whether the legacy window still opens a call.
	if _, ok, err := windowUntil(ctx, s, "legacy-bot", "mail", "send"); err != nil || ok {
		t.Errorf("windowUntil(legacy window) = %v, %v, want no window", ok, err)
	}

	if r, err := s.GetRequest(ctx, "r-notool"); err != nil || r.State != StateExpired || r.DecidedVia != "mcportal" {
		t.Errorf("request for minutes without a tool = %+v, %v, want it ended by mcportal", r, err)
	}
	if r, err := s.GetRequest(ctx, "r-call"); err != nil || r.State != StatePending {
		t.Errorf("request for a call = %+v, %v, want it still pending", r, err)
	}
	if r, err := s.GetRequest(ctx, "r-pending"); err != nil || r.State != StatePending {
		t.Errorf("request with a tool = %+v, %v, want it still pending", r, err)
	}
	if got, err := s.ListCancelable(ctx, 10); err != nil || len(got) != 1 || got[0].ID != "r-notool" {
		t.Errorf("ListCancelable() = %+v, %v, want the run of the ended request", got, err)
	}

	entries, err := s.ListAudit(ctx, 50, "")
	if err != nil {
		t.Fatal(err)
	}
	events := map[string]string{}
	for _, e := range entries {
		if e.Actor == "mcportal" {
			events[e.Bot] = e.Event
		}
	}
	if events["legacy-bot"] != "grant_ended" || events["delta"] != "expired" || len(events) != 2 {
		t.Errorf("audit entries of the upgrade = %v, want grant_ended for legacy-bot and expired for delta only", events)
	}
}

// A request that is still open when the database is upgraded to the cancel
// column must still get its run cancelled once MCPortal ends it; requests that
// were over before are history and are not cancelled.
func TestUpgradeKeepsOpenRequestsCancelable(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "data")
	oldDatabase(t, dir, 4, now)
	clk := clock.NewFake(now)
	s, err := Open(t.Context(), dir, clk)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if got, err := s.ListCancelable(ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("ListCancelable() right after the upgrade = %v, %v, want none (nothing was ended yet)", got, err)
	}
	clk.Advance(11 * time.Minute)
	if _, err := s.Sweep(ctx); err != nil { // MCPortal expires the open request itself
		t.Fatal(err)
	}
	got, err := s.ListCancelable(ctx, 10)
	if err != nil || len(got) != 1 || got[0].ID != "r-pending" || got[0].RunID != "run-pending" {
		t.Errorf("ListCancelable() after the open request expired = %+v, %v, want only r-pending with its run", got, err)
	}
}

// A database written by a newer MCPortal (a schema version this build does
// not know) is refused, and nothing in it is changed.
func TestNewerSchemaIsRefused(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	dir := filepath.Join(t.TempDir(), "data")
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	latest := migs[len(migs)-1].version
	oldDatabase(t, dir, latest, now)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, latest+1, now.Unix()); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := Open(t.Context(), dir, clock.NewFake(now))
	if err == nil {
		s.Close()
		t.Fatal("Open(database with a newer schema) = nil error, want a refusal")
	}
	if !errors.Is(err, ErrNewerSchema) {
		t.Errorf("Open(database with a newer schema) error = %v, want ErrNewerSchema", err)
	}
	if !strings.Contains(err.Error(), strconv.Itoa(latest+1)) {
		t.Errorf("error %q does not name the schema version found", err)
	}

	db, err = sql.Open("sqlite", "file:"+filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != latest+1 {
		t.Errorf("schema_migrations has %d rows, want %d: the refused database was changed", n, latest+1)
	}
}

// The current schema itself still opens.
func TestCurrentSchemaOpens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	s, err := Open(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(t.Context(), dir, nil); err != nil {
		t.Fatalf("reopening the current schema: %v", err)
	}
	s.Close()
}
