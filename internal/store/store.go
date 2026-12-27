// Package store holds MCPortal's state in SQLite (WAL mode) with embedded,
// ordered migrations.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"

	"github.com/WackEarl/mcportal/internal/clock"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// Store is the SQLite database. It is safe for concurrent use.
type Store struct {
	db    *sql.DB
	clock clock.Clock

	observer atomic.Pointer[GrantObserver]
}

// FileName is the database file inside the data directory.
const FileName = "mcportal.db"

// Open opens (and creates) the database in dir, which is created with mode
// 0700, and applies all pending migrations. clk is the source of all times
// the store writes itself; nil means the wall clock.
func Open(ctx context.Context, dir string, clk clock.Clock) (*Store, error) {
	if clk == nil {
		clk = clock.Real()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	// An existing directory (e.g. a volume) is tightened as well.
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit; 0700 is owner-only
		return nil, fmt.Errorf("protect data directory: %w", err)
	}
	path := filepath.Join(dir, FileName)
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	s := &Store{db: db, clock: clk}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close() // the migration error is the one that matters
		return nil, err
	}
	// The file may have been created now; keep it private.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("protect database file: %w", err)
	}
	return s, nil
}

// ErrNewerSchema means the database was written by a newer MCPortal.
var ErrNewerSchema = errors.New("database schema is newer than this MCPortal")

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// JournalMode returns the active journal mode (for checks and tests).
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
	return mode, err
}

// Synchronous returns the active synchronous level (0 OFF, 1 NORMAL, 2 FULL,
// 3 EXTRA; for checks and tests).
func (s *Store) Synchronous(ctx context.Context) (int, error) {
	var level int
	err := s.db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&level)
	return level, err
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		num, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil {
			return nil, fmt.Errorf("migration %q has no numeric prefix", e.Name())
		}
		body, err := fs.ReadFile(migrationFS, "migrations/"+e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: e.Name(), sql: string(body)})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	return out, nil
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER NOT NULL PRIMARY KEY, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		return fmt.Errorf("create migration table: %w", err)
	}
	migs, err := loadMigrations()
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	// A database written by a newer MCPortal may have a schema this version
	// does not understand. Refuse it instead of running on it.
	newest := 0
	if len(migs) > 0 {
		newest = migs[len(migs)-1].version
	}
	var found sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&found); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if int(found.Int64) > newest {
		return fmt.Errorf("%w: the database has schema version %d, this MCPortal knows up to %d; use a newer MCPortal", ErrNewerSchema, found.Int64, newest)
	}
	for _, m := range migs {
		if err := s.apply(ctx, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
	}
	return nil
}

func (s *Store) apply(ctx context.Context, m migration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = ?", m.version).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)", m.version, s.clock.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// SchemaVersion returns the highest applied migration.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&v)
	return int(v.Int64), err
}
