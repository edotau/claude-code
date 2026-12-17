package ctxstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// DatabaseSchemaVersion is the newest on-disk context schema this binary understands.
const DatabaseSchemaVersion = 2

const storeDDL = `
PRAGMA auto_vacuum = INCREMENTAL;

CREATE TABLE IF NOT EXISTS meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sources (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	worktree TEXT NOT NULL,
	path TEXT NOT NULL,
	session_id TEXT NOT NULL,
	agent TEXT NOT NULL,
	kind TEXT NOT NULL,
	label TEXT NOT NULL,
	bytes_total INTEGER NOT NULL DEFAULT 0,
	chunk_count INTEGER NOT NULL DEFAULT 0,
	mtime_ns INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '',
	created_ts INTEGER NOT NULL,
	created_at TEXT NOT NULL,
	accessed_ts INTEGER NOT NULL,
	UNIQUE (worktree, path)
);

CREATE INDEX IF NOT EXISTS idx_sources_session ON sources(session_id, created_ts DESC);
CREATE INDEX IF NOT EXISTS idx_sources_accessed ON sources(accessed_ts ASC);

CREATE TABLE IF NOT EXISTS chunks_doc (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
	ord INTEGER NOT NULL,
	start_line INTEGER NOT NULL,
	end_line INTEGER NOT NULL,
	context TEXT NOT NULL,
	title TEXT NOT NULL,
	body TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_chunks_source ON chunks_doc(source_id, ord);

CREATE VIRTUAL TABLE IF NOT EXISTS chunks_porter USING fts5(
	title,
	body,
	content = 'chunks_doc',
	content_rowid = 'id',
	tokenize = 'porter unicode61 remove_diacritics 2'
);

CREATE VIRTUAL TABLE IF NOT EXISTS chunks_tri USING fts5(
	body,
	content = 'chunks_doc',
	content_rowid = 'id',
	tokenize = 'trigram'
);

CREATE TRIGGER IF NOT EXISTS chunks_doc_ai AFTER INSERT ON chunks_doc BEGIN
	INSERT INTO chunks_porter(rowid, title, body) VALUES (new.id, new.title, new.body);
	INSERT INTO chunks_tri(rowid, body) VALUES (new.id, new.body);
END;

CREATE TRIGGER IF NOT EXISTS chunks_doc_ad AFTER DELETE ON chunks_doc BEGIN
	INSERT INTO chunks_porter(chunks_porter, rowid, title, body) VALUES ('delete', old.id, old.title, old.body);
	INSERT INTO chunks_tri(chunks_tri, rowid, body) VALUES ('delete', old.id, old.body);
END;

CREATE TRIGGER IF NOT EXISTS chunks_doc_au AFTER UPDATE ON chunks_doc BEGIN
	INSERT INTO chunks_porter(chunks_porter, rowid, title, body) VALUES ('delete', old.id, old.title, old.body);
	INSERT INTO chunks_tri(chunks_tri, rowid, body) VALUES ('delete', old.id, old.body);
	INSERT INTO chunks_porter(rowid, title, body) VALUES (new.id, new.title, new.body);
	INSERT INTO chunks_tri(rowid, body) VALUES (new.id, new.body);
END;

CREATE TABLE IF NOT EXISTS delta_pages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	key TEXT NOT NULL UNIQUE,
	session_id TEXT NOT NULL,
	worktree TEXT NOT NULL,
	agent TEXT NOT NULL,
	body TEXT NOT NULL,
	created_ts INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	worktree TEXT NOT NULL,
	agent TEXT NOT NULL,
	kind TEXT NOT NULL,
	tool TEXT NOT NULL DEFAULT '',
	key TEXT NOT NULL DEFAULT '',
	path TEXT NOT NULL DEFAULT '',
	ok INTEGER NOT NULL DEFAULT 1,
	exit_code INTEGER NOT NULL DEFAULT 0,
	raw_bytes INTEGER NOT NULL DEFAULT 0,
	returned_bytes INTEGER NOT NULL DEFAULT 0,
	body TEXT NOT NULL DEFAULT '',
	created_ts INTEGER NOT NULL,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id, seq DESC);
CREATE INDEX IF NOT EXISTS idx_events_worktree ON events(worktree, seq DESC);
CREATE INDEX IF NOT EXISTS idx_events_created ON events(created_ts ASC);
`

// URLFetcher downloads and normalizes HTTP/HTTPS content; a Store opened without one indexes no URL.
type URLFetcher func(ctx context.Context, rawURL string, maxBytes int64) (string, error)

// Options configures a Store over SQLite external-content FTS5 tables.
type Options struct {
	StateDir string
	DBPath   string
	Workdir  string
	ReadOnly bool
	Scrubber *redact.Scrubber
	FetchURL URLFetcher
	ExtraEnv []string
}

// Store implements memo.ContextStore backed by a single-copy external-content Porter + Trigram FTS5 SQLite DB.
type Store struct {
	db       *sql.DB
	dbPath   string
	stateDir string
	workdir  string
	readOnly bool
	scrubber *redact.Scrubber
	fetchURL URLFetcher
	extraEnv []string
	pruned   atomic.Int64
	cfgMu    sync.Mutex
	cfgs     map[string]cachedConfig
}

// cachedConfig is one workdir's loaded config and when it must be read again.
type cachedConfig struct {
	cfg   memo.CtxConfig
	until time.Time
}

// configTTL bounds how long an edited context-mode config file waits to take effect in a long-lived store.
const configTTL = 2 * time.Second

var _ memo.ContextStore = (*Store)(nil)

// Open opens or initializes the writable context-store SQLite database.
func Open(ctx context.Context, opts Options) (*Store, error) {
	dbPath := strings.TrimSpace(opts.DBPath)
	if dbPath == "" {
		dbPath = DefaultDBPath(opts.StateDir)
	}
	var (
		db  *sql.DB
		err error
	)
	if dbPath == ":memory:" {
		db, err = sqlite.OpenMemory()
	} else {
		db, err = sqlite.Open(dbPath)
	}
	if err != nil {
		return nil, fmt.Errorf("ctxstore: open %s: %w", dbPath, err)
	}
	s := newStoreHandle(db, dbPath, opts, false)
	if err := s.initSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing context-store database without creating files or mutating schema.
func OpenReadOnly(ctx context.Context, opts Options) (*Store, error) {
	dbPath := strings.TrimSpace(opts.DBPath)
	if dbPath == "" {
		dbPath = DefaultDBPath(opts.StateDir)
	}
	db, err := sqlite.OpenReadOnlyContext(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	return newStoreHandle(db, dbPath, opts, true), nil
}

func newStoreHandle(db *sql.DB, dbPath string, opts Options, readOnly bool) *Store {
	scrubber := opts.Scrubber
	if scrubber == nil {
		scrubber = redact.NewScrubber()
	}
	return &Store{
		db:       db,
		dbPath:   dbPath,
		stateDir: opts.StateDir,
		workdir:  opts.Workdir,
		readOnly: readOnly,
		scrubber: scrubber,
		fetchURL: opts.FetchURL,
		extraEnv: append([]string(nil), opts.ExtraEnv...),
	}
}

// Close releases the underlying SQLite connection handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DBPath returns the resolved SQLite database file path.
func (s *Store) DBPath() string { return s.dbPath }

func (s *Store) config(workdir string) memo.CtxConfig {
	if strings.TrimSpace(workdir) == "" {
		workdir = s.workdir
	}
	now := time.Now()
	s.cfgMu.Lock()
	c, ok := s.cfgs[workdir]
	s.cfgMu.Unlock()
	if ok && now.Before(c.until) {
		c.cfg.IgnoredDirs = slices.Clone(c.cfg.IgnoredDirs)
		return c.cfg
	}
	cfg := LoadConfig(s.stateDir, workdir)
	s.cfgMu.Lock()
	if s.cfgs == nil || len(s.cfgs) >= 64 {
		s.cfgs = make(map[string]cachedConfig, 4)
	}
	s.cfgs[workdir] = cachedConfig{cfg: cfg, until: now.Add(configTTL)}
	s.cfgMu.Unlock()
	cfg.IgnoredDirs = slices.Clone(cfg.IgnoredDirs)
	return cfg
}

func (s *Store) scrub(text string) string {
	if text == "" || s.scrubber == nil {
		return text
	}
	return s.scrubber.String(text)
}

func (s *Store) initSchema(ctx context.Context) error {
	var verStr string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&verStr)
	if err == nil {
		version, parseErr := strconv.Atoi(verStr)
		if parseErr != nil || version < 1 {
			return fmt.Errorf("ctxstore: invalid database schema version %q", verStr)
		}
		if version > DatabaseSchemaVersion {
			return fmt.Errorf("ctxstore: schema %d is newer than supported schema %d; use an updated harness", version, DatabaseSchemaVersion)
		}
		if version == DatabaseSchemaVersion {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		var exists int
		if checkErr := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = 'meta'`).Scan(&exists); checkErr != nil {
			return checkErr
		}
		if exists != 0 {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, storeDDL); err != nil {
		return fmt.Errorf("ctxstore: init schema: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES ('schema_version', ?)`,
		strconv.Itoa(DatabaseSchemaVersion))
	return err
}

// ProbeFTS5 verifies in-memory that SQLite supports external-content Porter and Trigram FTS5 tables.
func ProbeFTS5(ctx context.Context) error {
	db, err := sqlite.OpenMemory()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(ctx, storeDDL); err != nil {
		return err
	}
	var hits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_porter WHERE chunks_porter MATCH '"probe"'`).Scan(&hits); err != nil {
		return err
	}
	return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_tri WHERE chunks_tri MATCH '"probe"'`).Scan(&hits)
}

// Health inspects an open store's schema version, WAL mode, FTS5 readiness, row counts, and file size.
func (s *Store) Health(ctx context.Context) memo.CtxHealth {
	h := memo.CtxHealth{Schema: memo.CtxSchema, DBPath: s.dbPath, DBSizeBytes: s.dbSizeBytes()}
	var verStr, mode string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&verStr); err != nil {
		h.Error = err.Error()
		return h
	}
	h.SchemaVersion, _ = strconv.Atoi(verStr)
	_ = s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	h.WALMode = strings.EqualFold(mode, "wal") || s.dbPath == ":memory:"
	var dummy int
	h.FTS5Porter = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_porter WHERE chunks_porter MATCH '"healthprobe"'`).Scan(&dummy) == nil
	h.FTS5Trigram = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_tri WHERE chunks_tri MATCH '"healthprobe"'`).Scan(&dummy) == nil
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sources`).Scan(&h.SourcesCount)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunks_doc`).Scan(&h.ChunksCount)
	h.OK = h.SchemaVersion == DatabaseSchemaVersion && h.FTS5Porter && h.FTS5Trigram
	return h
}

func (s *Store) dbSizeBytes() int64 {
	if s.dbPath == "" || s.dbPath == ":memory:" {
		return 0
	}
	var total int64
	for _, suf := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(s.dbPath + suf); err == nil {
			total += info.Size()
		}
	}
	return total
}

// Prune evicts expired sources/events and trims least-recently-accessed sources when the DB exceeds MaxDatabaseMB.
func (s *Store) Prune(ctx context.Context, workdir string) error {
	if s.readOnly {
		return nil
	}
	return s.prune(ctx, s.config(workdir))
}

// pruneInterval spaces the sweep searches run; TTLs are days and the size ceiling is coarse, so a minute's lag is safe.
const pruneInterval = time.Minute

// pruneDue runs prune when this store has not swept within pruneInterval; one concurrent caller wins each sweep.
func (s *Store) pruneDue(ctx context.Context, cfg memo.CtxConfig) {
	now, last := time.Now().UnixMilli(), s.pruned.Load()
	if s.readOnly || now-last < pruneInterval.Milliseconds() || !s.pruned.CompareAndSwap(last, now) {
		return
	}
	_ = s.prune(ctx, cfg)
}

// prune evicts expired rows and enforces the size ceiling for cfg.
func (s *Store) prune(ctx context.Context, cfg memo.CtxConfig) error {
	nowMS := time.Now().UnixMilli()
	fileCut := nowMS - int64(cfg.FileTTLDays)*24*3600*1000
	outCut := nowMS - int64(cfg.OutputTTLDays)*24*3600*1000
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := deleteSourcesWhere(ctx, tx, `kind = 'file' AND accessed_ts < ?`, fileCut); err != nil {
			return err
		}
		if err := deleteSourcesWhere(ctx, tx, `kind != 'file' AND accessed_ts < ?`, outCut); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM delta_pages WHERE created_ts < ?`, outCut); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM events WHERE created_ts < ?`, outCut)
		return err
	})
	if err != nil {
		return err
	}
	return s.enforceSizeCeiling(ctx, int64(cfg.MaxDatabaseMB)<<20)
}

func (s *Store) enforceSizeCeiling(ctx context.Context, maxBytes int64) error {
	if maxBytes <= 0 || s.dbSizeBytes() <= maxBytes {
		return nil
	}
	used, err := s.liveDatabaseBytes(ctx)
	if err != nil {
		return err
	}
	if used <= maxBytes {
		return nil
	}
	err = sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		return deleteSourcesWhere(ctx, tx, `id IN (SELECT id FROM sources ORDER BY accessed_ts ASC LIMIT 64)`)
	})
	if err != nil {
		return err
	}
	_, _ = s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(128)`)
	return nil
}

// liveDatabaseBytes excludes reusable freelist pages; allocated file size alone must not evict fresh context.
func (s *Store) liveDatabaseBytes(ctx context.Context) (int64, error) {
	var pages, free, size int64
	err := s.db.QueryRowContext(ctx, `SELECT p.page_count, f.freelist_count, s.page_size
		FROM pragma_page_count p, pragma_freelist_count f, pragma_page_size s`).Scan(&pages, &free, &size)
	if err != nil {
		return 0, err
	}
	return max(0, pages-free) * size, nil
}

func deleteSourcesWhere(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_doc WHERE source_id IN (SELECT id FROM sources WHERE `+where+`)`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM sources WHERE `+where, args...)
	return err
}
