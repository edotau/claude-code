package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	// stampFlag marks single-schema hash stamps in PRAGMA user_version so they never collide with legacy v1..v999 ints.
	stampFlag        = 0x40000000
	legacyVersionCap = 1000
)

var errConcurrentSchemaChange = errors.New("sqlite: concurrent schema version change")

// Schema declares a store's single canonical SQLite DDL; Reconcile diffs live databases against it.
type Schema struct {
	Name          string // store name under migrations/, e.g. "memory", "ledger", "codegraph", "instruction"
	DDL           string // full current declarative SQL schema
	DBPath        string // empty for :memory: handles (skips on-disk migration index & backups)
	MigrationsDir string // optional override; default is <nearest "state" ancestor or dir(DBPath)>/migrations
}

// MigrationIndex is the machine-local index.json written under <migrationsDir>/<store>/.
type MigrationIndex struct {
	Schema       int              `json:"schema"`
	Store        string           `json:"store"`
	CurrentSeq   int              `json:"current_seq"`
	CurrentHash  string           `json:"current_hash"`
	CurrentStamp int              `json:"current_stamp"`
	CatalogHash  string           `json:"catalog_hash,omitempty"`
	Entries      []MigrationEntry `json:"entries"`
}

// MigrationEntry records one baseline, adopt, or drift migration applied on this machine.
type MigrationEntry struct {
	Seq        int    `json:"seq"`
	Kind       string `json:"kind"` // baseline, adopt, migrate
	FromHash   string `json:"from_hash,omitempty"`
	ToHash     string `json:"to_hash"`
	Stamp      int    `json:"stamp"`
	SchemaFile string `json:"schema_file"`
	StepFile   string `json:"step_file,omitempty"`
	DBPath     string `json:"db_path,omitempty"`
	Summary    string `json:"summary,omitempty"`
	AppliedAt  string `json:"applied_at"`
}

// DriftReport describes whether a live SQLite database matches code's single Schema without mutating it.
type DriftReport struct {
	Store       string   `json:"store"`
	DBPath      string   `json:"db_path"`
	IndexPath   string   `json:"index_path,omitempty"`
	Exists      bool     `json:"exists"`
	InSync      bool     `json:"in_sync"`
	CurrentHash string   `json:"current_hash,omitempty"`
	TargetHash  string   `json:"target_hash"`
	Seq         int      `json:"seq,omitempty"`
	Statements  []string `json:"statements,omitempty"`
}

type ddlCacheEntry struct {
	hash  string
	stamp int
	once  sync.Once
	cat   dbCatalog
	err   error
}

var targetDDLCache sync.Map // raw DDL string -> *ddlCacheEntry

type matchCacheKey struct {
	dbPath     string
	dbModNS    int64
	dbSize     int64
	userVer    int
	schemaVer  int
	targetHash string
}

type cachedMigrationIndex struct {
	modNS int64
	size  int64
	idx   MigrationIndex
}

var (
	matchCacheMu sync.RWMutex
	matchCache   = map[matchCacheKey]struct{}{}

	migIndexCacheMu sync.RWMutex
	migIndexCache   = map[string]cachedMigrationIndex{}
)

func schemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var ver int
	if err := db.QueryRowContext(ctx, "PRAGMA schema_version").Scan(&ver); err != nil {
		return 0, err
	}
	return ver, nil
}

func lookupMatchCache(dbPath string, userVer, schemaVer int, targetHash string) (matchCacheKey, bool, bool) {
	clean := filepath.Clean(dbPath)
	info, err := os.Stat(clean)
	if err != nil {
		return matchCacheKey{}, false, false
	}
	key := matchCacheKey{
		dbPath: clean, dbModNS: info.ModTime().UnixNano(), dbSize: info.Size(),
		userVer: userVer, schemaVer: schemaVer, targetHash: targetHash,
	}
	matchCacheMu.RLock()
	_, ok := matchCache[key]
	matchCacheMu.RUnlock()
	return key, true, ok
}

func storeMatchCache(key matchCacheKey) {
	matchCacheMu.Lock()
	if len(matchCache) >= 256 {
		clear(matchCache)
	}
	matchCache[key] = struct{}{}
	matchCacheMu.Unlock()
}

func invalidateMatchCache(dbPath string) {
	if dbPath == "" {
		return
	}
	clean := filepath.Clean(dbPath)
	matchCacheMu.Lock()
	for k := range matchCache {
		if k.dbPath == clean {
			delete(matchCache, k)
		}
	}
	matchCacheMu.Unlock()
}

func cachedDDL(ddl string) *ddlCacheEntry {
	if v, ok := targetDDLCache.Load(ddl); ok {
		return v.(*ddlCacheEntry)
	}
	sum := sha256.Sum256([]byte(normalizeSQL(ddl)))
	entry := &ddlCacheEntry{
		hash:  hex.EncodeToString(sum[:8]),
		stamp: int(stampFlag | (binary.BigEndian.Uint32(sum[:4]) & 0x3fffffff)),
	}
	actual, _ := targetDDLCache.LoadOrStore(ddl, entry)
	return actual.(*ddlCacheEntry)
}

// SchemaHash returns the 16-hex-char SHA-256 fingerprint of a normalized DDL schema.
func SchemaHash(ddl string) string {
	return cachedDDL(ddl).hash
}

// SchemaStamp returns a deterministic positive 31-bit integer (bit 30 set) stored in PRAGMA user_version.
func SchemaStamp(ddl string) int {
	return cachedDDL(ddl).stamp
}

// Matches reports whether a read-only database handle satisfies s.DDL, checking index.json's catalog hash first.
func Matches(ctx context.Context, db *sql.DB, s Schema) bool {
	ver, err := UserVersion(ctx, db)
	if err != nil {
		return false
	}
	if ver == SchemaStamp(s.DDL) {
		targetHash := SchemaHash(s.DDL)
		var key matchCacheKey
		var canCache bool
		if s.DBPath != "" {
			if sv, err := schemaVersion(ctx, db); err == nil {
				var hit bool
				if key, canCache, hit = lookupMatchCache(s.DBPath, ver, sv, targetHash); hit {
					return true
				}
			}
		}
		matched := false
		if storeDir := resolveStoreMigrationsDir(s); storeDir != "" && fastPathSynced(ctx, db, storeDir, targetHash) {
			matched = true
		} else {
			matched = catalogMatches(ctx, db, s.DDL)
		}
		if matched && canCache {
			storeMatchCache(key)
		}
		return matched
	}
	if ver <= 0 || ver >= legacyVersionCap {
		return false
	}
	return catalogMatches(ctx, db, s.DDL)
}

// MatchesSchema reports whether a read-only database handle satisfies ddl without mutating the database.
func MatchesSchema(ctx context.Context, db *sql.DB, ddl string) bool {
	return Matches(ctx, db, Schema{DDL: ddl})
}

func catalogMatches(ctx context.Context, db *sql.DB, ddl string) bool {
	target, err := loadTargetCatalog(ctx, ddl)
	if err != nil {
		return false
	}
	live, err := loadCatalog(ctx, db)
	if err != nil {
		return false
	}
	plan, err := diffCatalogs(live, target, ddl)
	return err == nil && plan.empty()
}

// Reconcile aligns db with s.DDL and records the schema snapshot and drift SQL in migrations/<store>/.
func Reconcile(ctx context.Context, db *sql.DB, s Schema) error {
	if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.DDL) == "" {
		return errors.New("sqlite: schema requires non-empty Name and DDL")
	}
	targetHash := SchemaHash(s.DDL)
	targetStamp := SchemaStamp(s.DDL)
	storeDir := resolveStoreMigrationsDir(s)
	invalidateMatchCache(s.DBPath)
	defer invalidateMatchCache(s.DBPath)

	for range 2 {
		ver, err := UserVersion(ctx, db)
		if err != nil {
			return err
		}
		if ver == targetStamp && fastPathSynced(ctx, db, storeDir, targetHash) {
			return nil
		}
		err = reconcileSlow(ctx, db, s, storeDir, ver, targetHash, targetStamp)
		if !errors.Is(err, errConcurrentSchemaChange) {
			return err
		}
	}
	return errConcurrentSchemaChange
}

func fastPathSynced(ctx context.Context, db *sql.DB, storeDir, targetHash string) bool {
	if storeDir == "" {
		return false // :memory: handles have no migration index; always inspect live catalog directly
	}
	idx := loadMigrationIndex(storeDir, "")
	if idx.CurrentHash != targetHash || idx.CurrentSeq == 0 || idx.CatalogHash == "" {
		return false
	}
	liveHash, err := catalogFingerprint(ctx, db)
	return err == nil && liveHash == idx.CatalogHash
}

func catalogFingerprint(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_schema
		WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	h := sha256.New()
	for rows.Next() {
		var typ, name, tbl, rawSQL string
		if err := rows.Scan(&typ, &name, &tbl, &rawSQL); err != nil {
			return "", err
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\n", typ, name, tbl, rawSQL)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
}

func reconcileSlow(
	ctx context.Context, db *sql.DB, s Schema, storeDir string, prevVer int, targetHash string, targetStamp int,
) error {
	target, err := loadTargetCatalog(ctx, s.DDL)
	if err != nil {
		return err
	}
	live, err := loadCatalog(ctx, db)
	if err != nil {
		return err
	}
	plan, err := diffCatalogs(live, target, s.DDL)
	if err != nil {
		return err
	}
	if plan.Kind == "migrate" {
		if err := verifyPlanInMemory(ctx, live, target, plan); err != nil {
			return err
		}
	}
	idx := loadMigrationIndex(storeDir, s.Name)
	fromHash := previousHashLabel(idx, prevVer, live.empty())
	if plan.Kind == "migrate" && s.DBPath != "" {
		if err := backupLabel(ctx, s.DBPath, fromHash); err != nil {
			return err
		}
	}
	applied, err := execDriftPlan(ctx, db, plan, prevVer, targetStamp)
	if err != nil {
		return err
	}
	if storeDir == "" {
		return nil
	}
	catHash, err := catalogFingerprint(ctx, db)
	if err != nil {
		return err
	}
	return recordMigrationLocked(ctx, storeDir, s, plan, target, applied, fromHash, targetHash, catHash, targetStamp)
}

func recordMigrationLocked(
	ctx context.Context, storeDir string, s Schema, plan driftPlan, target dbCatalog,
	applied bool, fromHash, targetHash, catHash string, targetStamp int,
) error {
	unlock, err := acquireIndexLock(ctx, storeDir)
	if err != nil {
		return err
	}
	defer unlock()
	idx := loadMigrationIndex(storeDir, s.Name)
	if !applied && idx.CurrentHash == targetHash && idx.CatalogHash == catHash && idx.CurrentSeq > 0 {
		return nil
	}
	if !applied {
		plan = driftPlan{Kind: "adopt", Summary: catalogSummary("adopted matching schema", target)}
	}
	return recordMigration(storeDir, idx, s, plan, fromHash, targetHash, catHash, targetStamp)
}

func acquireIndexLock(ctx context.Context, storeDir string) (func(), error) {
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return nil, fmt.Errorf("sqlite: mkdir %s: %w", storeDir, err)
	}
	lockPath := filepath.Join(storeDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("sqlite: create lock %s: %w", lockPath, err)
	}
	_ = f.Close()
	for {
		locked, ok, err := fsx.OpenLocked(lockPath)
		if err != nil {
			return nil, fmt.Errorf("sqlite: lock %s: %w", lockPath, err)
		}
		if ok {
			return func() { _ = locked.Close() }, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Inspect checks a database file read-only against s.DDL and its machine migration index without modifying anything.
func Inspect(ctx context.Context, s Schema) (DriftReport, error) {
	rep := DriftReport{Store: s.Name, DBPath: s.DBPath, TargetHash: SchemaHash(s.DDL)}
	storeDir := resolveStoreMigrationsDir(s)
	if storeDir != "" {
		rep.IndexPath = filepath.Join(storeDir, "index.json")
		idx := loadMigrationIndex(storeDir, s.Name)
		rep.Seq, rep.CurrentHash = idx.CurrentSeq, idx.CurrentHash
	}
	if _, err := os.Stat(s.DBPath); errors.Is(err, os.ErrNotExist) {
		return rep, nil
	}
	rep.Exists = true
	db, err := OpenReadOnlyContext(ctx, s.DBPath)
	if err != nil {
		return rep, err
	}
	defer func() { _ = db.Close() }()
	ver, err := UserVersion(ctx, db)
	if err != nil {
		return rep, err
	}
	if ver == SchemaStamp(s.DDL) && fastPathSynced(ctx, db, storeDir, rep.TargetHash) {
		rep.InSync, rep.CurrentHash = true, rep.TargetHash
		return rep, nil
	}
	target, err := loadTargetCatalog(ctx, s.DDL)
	if err != nil {
		return rep, err
	}
	live, err := loadCatalog(ctx, db)
	if err != nil {
		return rep, err
	}
	plan, err := diffCatalogs(live, target, s.DDL)
	if err != nil {
		return rep, err
	}
	rep.InSync = plan.empty()
	rep.Statements = plan.Statements
	return rep, nil
}

// execDriftPlan pins one connection for PRAGMAs and the write transaction, re-checking user_version under lock.
func execDriftPlan(ctx context.Context, db *sql.DB, plan driftPlan, expectedVer, targetStamp int) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = conn.Close() }()
	if plan.NeedsFKOff {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
			return false, err
		}
		if _, err := conn.ExecContext(ctx, "PRAGMA legacy_alter_table=ON"); err != nil {
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
			return false, err
		}
		defer func() {
			_, _ = conn.ExecContext(context.Background(), "PRAGMA legacy_alter_table=OFF")
			_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys=ON")
		}()
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	applied, err := runDriftTx(ctx, tx, plan, expectedVer, targetStamp)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return applied, nil
}

func runDriftTx(ctx context.Context, tx *sql.Tx, plan driftPlan, expectedVer, targetStamp int) (bool, error) {
	if targetStamp > 0 {
		var cur int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&cur); err != nil {
			return false, fmt.Errorf("sqlite: read user_version: %w", err)
		}
		if cur == targetStamp && (cur != expectedVer || plan.empty()) {
			return false, nil
		}
		if cur != expectedVer {
			return false, errConcurrentSchemaChange
		}
	}
	for _, stmt := range plan.Statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return false, fmt.Errorf("sqlite: exec %q: %w", truncSQL(stmt), err)
		}
	}
	if plan.NeedsFKOff {
		if err := checkForeignKeys(ctx, tx); err != nil {
			return false, err
		}
	}
	if targetStamp > 0 {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", targetStamp)); err != nil {
			return false, err
		}
	}
	return true, nil
}

func checkForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("sqlite: foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		var tbl, parent string
		var rowid, fkid sql.NullInt64
		_ = rows.Scan(&tbl, &rowid, &parent, &fkid)
		return fmt.Errorf("sqlite: foreign key violation on %s -> %s", tbl, parent)
	}
	return rows.Err()
}

func resolveStoreMigrationsDir(s Schema) string {
	if s.MigrationsDir != "" {
		return filepath.Join(s.MigrationsDir, s.Name)
	}
	if s.DBPath == "" {
		return ""
	}
	clean := filepath.Clean(s.DBPath)
	for cur := filepath.Dir(clean); ; cur = filepath.Dir(cur) {
		if filepath.Base(cur) == "state" {
			return filepath.Join(cur, "migrations", s.Name)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
	}
	return filepath.Join(filepath.Dir(clean), "migrations", s.Name)
}

func loadMigrationIndex(storeDir, store string) MigrationIndex {
	idx := MigrationIndex{Schema: 1, Store: store}
	if storeDir == "" {
		return idx
	}
	path := filepath.Join(storeDir, "index.json")
	info, err := os.Stat(path)
	if err != nil {
		return idx
	}
	modNS, size := info.ModTime().UnixNano(), info.Size()
	migIndexCacheMu.RLock()
	cached, ok := migIndexCache[path]
	migIndexCacheMu.RUnlock()
	if ok && cached.modNS == modNS && cached.size == size {
		out := cached.idx
		out.Entries = slices.Clone(out.Entries)
		if out.Store == "" {
			out.Store = store
		}
		return out
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return idx
	}
	_ = json.Unmarshal(raw, &idx)
	if idx.Schema == 0 {
		idx.Schema = 1
	}
	if idx.Store == "" {
		idx.Store = store
	}
	migIndexCacheMu.Lock()
	if len(migIndexCache) >= 128 {
		clear(migIndexCache)
	}
	stored := idx
	stored.Entries = slices.Clone(idx.Entries)
	migIndexCache[path] = cachedMigrationIndex{modNS: modNS, size: size, idx: stored}
	migIndexCacheMu.Unlock()
	return idx
}

func previousHashLabel(idx MigrationIndex, prevVer int, empty bool) string {
	if empty {
		return "empty"
	}
	if idx.CurrentHash != "" {
		return idx.CurrentHash
	}
	if prevVer > 0 && prevVer < legacyVersionCap {
		return fmt.Sprintf("v%d", prevVer)
	}
	return "unknown"
}

func recordMigration(
	storeDir string, idx MigrationIndex, s Schema, plan driftPlan, fromHash, targetHash, catHash string, targetStamp int,
) error {
	seq := idx.CurrentSeq + 1
	schemaRel := filepath.ToSlash(filepath.Join("schemas", fmt.Sprintf("%04d_%s.sql", seq, targetHash)))
	if err := writeFileAtomic(filepath.Join(storeDir, filepath.FromSlash(schemaRel)),
		[]byte(strings.TrimSpace(s.DDL)+"\n")); err != nil {
		return err
	}
	stepRel := ""
	if plan.Kind == "migrate" && len(plan.Statements) > 0 {
		stepRel = filepath.ToSlash(filepath.Join("steps", fmt.Sprintf("%04d_%s_to_%s.sql", seq, fromHash, targetHash)))
		body := fmt.Sprintf("-- store: %s  from: %s  to: %s\n", s.Name, fromHash, targetHash) +
			strings.Join(plan.Statements, ";\n") + ";\n"
		if err := writeFileAtomic(filepath.Join(storeDir, filepath.FromSlash(stepRel)), []byte(body)); err != nil {
			return err
		}
	}
	idx.Store = s.Name
	idx.CurrentSeq = seq
	idx.CurrentHash = targetHash
	idx.CurrentStamp = targetStamp
	idx.CatalogHash = catHash
	idx.Entries = append(idx.Entries, MigrationEntry{
		Seq: seq, Kind: plan.Kind, FromHash: fromHash, ToHash: targetHash, Stamp: targetStamp,
		SchemaFile: schemaRel, StepFile: stepRel, DBPath: s.DBPath, Summary: plan.Summary,
		AppliedAt: time.Now().UTC().Format(time.RFC3339),
	})
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	indexPath := filepath.Join(storeDir, "index.json")
	if err := writeFileAtomic(indexPath, append(raw, '\n')); err != nil {
		return err
	}
	migIndexCacheMu.Lock()
	delete(migIndexCache, indexPath)
	migIndexCacheMu.Unlock()
	return nil
}

func backupLabel(ctx context.Context, dbPath, label string) error {
	dir, err := os.MkdirTemp(filepath.Dir(dbPath), ".backup-*")
	if err != nil {
		return fmt.Errorf("sqlite: backup dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	temp := filepath.Join(dir, "snapshot.db")
	if err := Snapshot(ctx, dbPath, temp); err != nil {
		return err
	}
	dst := fmt.Sprintf("%s.bak-%s", dbPath, label)
	if err := os.Rename(temp, dst); err != nil {
		return fmt.Errorf("sqlite: write backup %s: %w", dst, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("sqlite: mkdir %s: %w", filepath.Dir(path), err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

func truncSQL(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		return s[:120] + "..."
	}
	return s
}
