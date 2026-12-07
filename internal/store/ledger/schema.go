package ledger

import (
	"context"
	"database/sql"
	"errors"

	"github.com/edotau/claude-code/internal/store/sqlite"
)

// sqliteSchemaVersion numbers the index layout; it moves independently of the UsageRow SchemaVersion.
const sqliteSchemaVersion = 3

const schemaV1 = `
CREATE TABLE IF NOT EXISTS usage_rows (
	id TEXT PRIMARY KEY,
	ts TEXT NOT NULL,
	day TEXT NOT NULL,
	source TEXT NOT NULL,
	agent TEXT,
	provider TEXT,
	profile TEXT,
	model TEXT,
	billing TEXT,
	input_tokens INTEGER,
	output_tokens INTEGER,
	cache_read INTEGER,
	cache_write INTEGER,
	reasoning INTEGER,
	requests INTEGER,
	usd_micros INTEGER,
	shadow_micros INTEGER,
	run_id TEXT,
	dispatch_id TEXT,
	session_id TEXT,
	duration_ms INTEGER,
	tries_json TEXT,
	losses_json TEXT
);
CREATE INDEX IF NOT EXISTS idx_usage_rows_day ON usage_rows(day);
CREATE INDEX IF NOT EXISTS idx_usage_rows_provider_profile_day ON usage_rows(provider, profile, day);
CREATE INDEX IF NOT EXISTS idx_usage_rows_dispatch_id ON usage_rows(dispatch_id);

CREATE TABLE IF NOT EXISTS cursors (
	source TEXT PRIMARY KEY,
	path TEXT NOT NULL,
	offset INTEGER NOT NULL,
	mtime_ns INTEGER NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS holds (
	id TEXT PRIMARY KEY,
	provider TEXT,
	profile TEXT,
	dispatch_id TEXT,
	estimated_micros INTEGER,
	action TEXT,
	created_at TEXT,
	released_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_holds_active ON holds(provider, profile, released_at);
`

var schemaSteps = []sqlite.Step{
	{
		Version: 1,
		Name:    "init_ledger",
		SQL:     schemaV1,
	},
	{
		// Added as a step, not in schemaV1: an index already at version 1 never re-runs its CREATE TABLE.
		Version: 2,
		Name:    "usage_rows_price_ref_estimated",
		SQL:     "ALTER TABLE usage_rows ADD COLUMN price_ref TEXT;\nALTER TABLE usage_rows ADD COLUMN estimated INTEGER;",
	},
	{
		Version: sqliteSchemaVersion,
		Name:    "usage_rows_try",
		SQL:     "ALTER TABLE usage_rows ADD COLUMN try INTEGER;",
	},
}

// Store pairs the SQLite WAL usage index with the JSONL append log.
type Store struct {
	db      *sql.DB
	dbPath  string
	logPath string
}

// Open opens (or creates) the SQLite WAL index at dbPath and migrates it to the current schema.
func Open(ctx context.Context, dbPath, logPath string) (*Store, error) {
	if dbPath == "" {
		return nil, errors.New("ledger: empty db path")
	}
	var (
		db          *sql.DB
		err         error
		migratePath = dbPath
	)
	if dbPath == ":memory:" {
		db, err = sqlite.OpenMemory()
		migratePath = ""
	} else {
		db, err = sqlite.Open(dbPath)
	}
	if err != nil {
		return nil, err
	}
	if err := sqlite.Migrate(ctx, db, migratePath, schemaSteps); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, dbPath: dbPath, logPath: logPath}, nil
}

// OpenReadOnly opens an existing SQLite index read-only without running migrations.
func OpenReadOnly(ctx context.Context, dbPath, logPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, err := sqlite.OpenReadOnlyContext(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, dbPath: dbPath, logPath: logPath}, nil
}

// Close closes the underlying SQLite database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB returns the underlying database handle.
func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// DBPath returns the path to the SQLite index file.
func (s *Store) DBPath() string {
	if s == nil {
		return ""
	}
	return s.dbPath
}

// LogPath returns the path to the JSONL append log.
func (s *Store) LogPath() string {
	if s == nil {
		return ""
	}
	return s.logPath
}

// Log returns a Log handle for the store's JSONL append log.
func (s *Store) Log() *Log {
	if s == nil {
		return NewLog("")
	}
	return NewLog(s.logPath)
}
