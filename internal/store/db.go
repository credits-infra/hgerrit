package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS changes (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	state TEXT NOT NULL,
	round INTEGER NOT NULL DEFAULT 0,
	current_ps INTEGER NOT NULL DEFAULT 0,
	base_ref TEXT NOT NULL,
	base_sha TEXT NOT NULL,
	created_by TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS patchsets (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	ps_num INTEGER NOT NULL,
	ref_name TEXT NOT NULL,
	commit_sha TEXT NOT NULL,
	tree_sha TEXT NOT NULL,
	worktree_path TEXT NOT NULL,
	verified_score INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	UNIQUE(change_id, ps_num)
);

CREATE TABLE IF NOT EXISTS threads (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	ps_num INTEGER NOT NULL,
	author TEXT NOT NULL,
	file_path TEXT NOT NULL,
	line INTEGER NOT NULL DEFAULT 0,
	body TEXT NOT NULL,
	status TEXT NOT NULL,
	triage_decision TEXT NOT NULL DEFAULT '',
	triage_rationale TEXT NOT NULL DEFAULT '',
	triage_evidence TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS thread_replies (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	thread_id INTEGER NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	author TEXT NOT NULL,
	role TEXT NOT NULL,
	body TEXT NOT NULL,
	counterexample TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS votes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	ps_num INTEGER NOT NULL,
	actor TEXT NOT NULL,
	axis TEXT NOT NULL,
	score INTEGER NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE(change_id, ps_num, actor, axis)
);

CREATE TABLE IF NOT EXISTS todo_fixes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	ps_num INTEGER NOT NULL,
	priority TEXT NOT NULL,
	source TEXT NOT NULL,
	file_path TEXT NOT NULL DEFAULT '',
	line INTEGER NOT NULL DEFAULT 0,
	instruction TEXT NOT NULL,
	status TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS reviewer_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	ps_num INTEGER NOT NULL,
	actor TEXT NOT NULL,
	driver TEXT NOT NULL,
	status TEXT NOT NULL,
	exit_code INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	log_path TEXT NOT NULL DEFAULT '',
	skipped INTEGER NOT NULL DEFAULT 0,
	started_at TEXT NOT NULL,
	finished_at TEXT NOT NULL DEFAULT '',
	UNIQUE(change_id, ps_num, actor)
);

CREATE TABLE IF NOT EXISTS audit_logs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
	actor TEXT NOT NULL,
	role TEXT NOT NULL,
	action TEXT NOT NULL,
	detail TEXT NOT NULL,
	created_at TEXT NOT NULL
);
`

// Store wraps SQLite state persistence under <gitCommonDir>/hgerrit/state.db.
type Store struct {
	db     *sql.DB
	dbPath string
}

// Tx executes statements on a single SQLite connection inside BEGIN IMMEDIATE.
type Tx struct {
	conn *sql.Conn
}

func (t *Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.conn.ExecContext(ctx, query, args...)
}

func (t *Tx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.conn.QueryContext(ctx, query, args...)
}

func (t *Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.conn.QueryRowContext(ctx, query, args...)
}

// Open opens (or initializes) state.db with WAL, busy_timeout=5000, and foreign_keys=ON.
func Open(gitCommonDir string) (*Store, error) {
	dir := filepath.Join(gitCommonDir, "hgerrit")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create hgerrit dir: %w", err)
	}
	dbPath := filepath.Join(dir, "state.db")
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(4)

	s := &Store{db: db, dbPath: dbPath}
	if err := s.verifyAndMigrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DBPath returns the path to state.db.
func (s *Store) DBPath() string {
	return s.dbPath
}

// Pragmas returns the active journal_mode, busy_timeout, and foreign_keys settings.
func (s *Store) Pragmas(ctx context.Context) (journalMode string, busyTimeout int, foreignKeys int, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", 0, 0, err
	}
	defer conn.Close()

	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		return "", 0, 0, err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&busyTimeout); err != nil {
		return "", 0, 0, err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&foreignKeys); err != nil {
		return "", 0, 0, err
	}
	return strings.ToLower(journalMode), busyTimeout, foreignKeys, nil
}

func (s *Store) verifyAndMigrate(ctx context.Context) error {
	journalMode, busyTimeout, foreignKeys, err := s.Pragmas(ctx)
	if err != nil {
		return fmt.Errorf("verify pragmas: %w", err)
	}
	if journalMode != "wal" {
		return fmt.Errorf("expected journal_mode=wal, got %q", journalMode)
	}
	if busyTimeout != 5000 {
		return fmt.Errorf("expected busy_timeout=5000, got %d", busyTimeout)
	}
	if foreignKeys != 1 {
		return fmt.Errorf("expected foreign_keys=1, got %d", foreignKeys)
	}

	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx, schemaSQL)
		return err
	})
}

// WithImmediateTx runs fn on a dedicated connection inside a BEGIN IMMEDIATE transaction.
func (s *Store) WithImmediateTx(ctx context.Context, fn func(*Tx) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE;"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}

	committed := false
	defer func() {
		if r := recover(); r != nil {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK;")
			panic(r)
		}
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK;")
		}
	}()

	if err := fn(&Tx{conn: conn}); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT;"); err != nil {
		return fmt.Errorf("commit immediate: %w", err)
	}
	committed = true
	return nil
}
