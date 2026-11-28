package shadow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/sqlite"
)

// sqlBankStore is the bank seam over the shadow db: one row per entry; a Version is the row's counter, never reused.
type sqlBankStore struct{ db *sql.DB }

func init() {
	memory.OpenBankStore = openBankStore
}

// openBankStore opens and migrates per call; the import takes the bank lock unless locked says the caller holds it.
func openBankStore(locked bool) (memory.BankStore, func() error, error) {
	// migration and the imported() check stay unlocked: the worst case is a redundant import
	db, err := openMigratedShadow(context.Background())
	if err != nil {
		return nil, nil, err
	}
	// once the db is imported the open skips the import: the export guard owns outside edits
	if !imported(db) {
		var docs []string
		run := func() (err error) { docs, _, err = importShadow(); return err }
		if locked {
			err = run()
		} else {
			err = memory.WithBankLock(0, run)
		}
		if err == nil && len(docs) > 0 {
			err = fmt.Errorf("memory: docs do not round-trip through the db: %s", strings.Join(docs, ", "))
		}
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
	}
	var once sync.Once
	var cerr error
	return sqlBankStore{db: db}, func() error {
		once.Do(func() { cerr = db.Close() })
		return cerr
	}, nil
}

func imported(db *sql.DB) bool {
	var n int
	err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM meta WHERE key = ?`, metaImported).Scan(&n)
	return err == nil && n > 0
}

// importShadow imports changed docs and lists the divergent ones; changed means that set moved since meta diverged.
func importShadow() (docs []string, changed bool, err error) {
	if _, err := os.Stat(ShadowDBPath()); err != nil {
		if errors.Is(err, fs.ErrNotExist) { // no shadow yet: nothing verified, nothing logged
			return nil, false, nil
		}
		return nil, false, err
	}
	ctx := context.Background()
	db, err := openMigratedShadow(ctx)
	if err != nil {
		return nil, false, err
	}
	defer db.Close()
	report, err := shadowSync(ctx, db, paths.MemoryStoreDir(), false)
	docs = report.Mismatched
	slices.Sort(docs)
	var prev string
	qerr := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'diverged'`).Scan(&prev)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return docs, false, errors.Join(err, qerr)
	}
	now := strings.Join(docs, "\n")
	if changed = now != prev; changed { // stored even on a failed import, so a partial set logs once
		_, serr := db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('diverged', ?)`, now)
		err = errors.Join(err, serr)
	}
	return docs, changed, err
}

var _ memory.BankStore = sqlBankStore{}

// entryRow is one live entries row with the ids a write needs.
type entryRow struct {
	rowid   int64
	version int
	entry   memory.DocEntry
}

// bankState is the bank as the rows hold it: docs, their rows in seq order, and each ref's Version.
type bankState struct {
	docs     map[string]memory.Doc
	rows     map[string][]entryRow
	versions memory.Versions
}

func (s sqlBankStore) Load() (map[string]memory.Doc, memory.Versions, error) {
	ctx := context.Background()
	st := bankState{}
	err := sqlite.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		st, err = loadBank(ctx, tx, nil)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return st.docs, st.versions, nil
}

// Apply runs b in one transaction; a stale base (*memory.ConflictError) or a failed op writes nothing.
func (s sqlBankStore) Apply(b memory.Batch, base memory.Versions, now time.Time) ([]memory.OpResult, error) {
	ctx := context.Background()
	var results []memory.OpResult
	err := sqlite.Tx(ctx, s.db, func(tx *sql.Tx) error {
		st, err := loadBank(ctx, tx, archiveKeys(b, now))
		if err != nil {
			return err
		}
		if err := checkBase(b, base, st.versions); err != nil {
			return err
		}
		var next map[string]memory.Doc
		next, results, err = memory.ApplyDocs(st.docs, b, now)
		if err != nil {
			return err
		}
		if err := writeBank(ctx, tx, st, next); err != nil {
			return err
		}
		return execEntryCount(ctx, tx)
	})
	return results, err
}

// checkBase refuses the first op on an entry that is ambiguous, has no base to check, or moved past its base.
func checkBase(b memory.Batch, base, cur memory.Versions) error {
	for i, o := range b.Ops {
		have, known := cur[o.ID]
		want := base[o.ID]
		unchecked := want == "" && (o.Read != "" || strings.HasPrefix(o.ID, "z"))
		if o.ID == "" || (!known && want == "") || (unchecked && have != "") || (want != "" && have == want) {
			continue
		}
		return &memory.ConflictError{Op: i, Ref: o.ID, Base: want, Current: have}
	}
	return nil
}

// archiveKeys are the archive docs b's archive ops can name: each bank file's month of now, plus archive/ targets.
func archiveKeys(b memory.Batch, now time.Time) []string {
	var keys []string
	for _, name := range memory.BankFiles() {
		keys = append(keys, "archive/"+strings.TrimSuffix(name, ".md")+"-"+now.Format("2006-01")+".md")
	}
	for _, o := range b.Ops {
		if strings.HasPrefix(o.Target, "archive/") && !slices.Contains(keys, o.Target) {
			keys = append(keys, o.Target)
		}
	}
	return keys
}

// loadBank loads the bank files and the named archive docs; archive rows stay out of versions, keeping refs unique.
func loadBank(ctx context.Context, tx *sql.Tx, archives []string) (bankState, error) {
	st := bankState{docs: map[string]memory.Doc{}, rows: map[string][]entryRow{}, versions: memory.Versions{}}
	bank := memory.BankFiles()
	for _, name := range append(slices.Clone(bank), archives...) {
		d, err := loadDoc(ctx, tx, name)
		if err != nil {
			return bankState{}, err
		}
		st.docs[name] = d.Doc
		st.rows[name] = d.rows
		if !slices.Contains(bank, name) {
			continue
		}
		for _, r := range d.rows {
			ref := r.entry.Ref()
			if _, seen := st.versions[ref]; seen {
				st.versions[ref] = ""
			} else {
				st.versions[ref] = memory.Version(strconv.Itoa(r.version))
			}
		}
	}
	return st, nil
}

type loadedDoc struct {
	memory.Doc
	rows []entryRow
}

// loadDoc rebuilds one bank file's Doc from its rows; a file with no docs row is an empty doc.
func loadDoc(ctx context.Context, tx *sql.Tx, name string) (loadedDoc, error) {
	var header, grammar string
	var hidden, front sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT header, hidden, frontmatter, grammar FROM docs WHERE path = ?`, name).
		Scan(&header, &hidden, &front, &grammar)
	if err == sql.ErrNoRows {
		return loadedDoc{Doc: memory.ParseDoc(name, nil)}, nil
	}
	if err != nil {
		return loadedDoc{}, fmt.Errorf("memory: sql store load %s: %w", name, err)
	}
	d := memory.ParseDoc(name, nil)
	d.Header, d.Hidden, d.Front = header, splitOrNil(hidden), splitOrNil(front)
	rows, err := tx.QueryContext(ctx, `SELECT rowid, id, seq, kind, lines, date, version FROM entries
		WHERE doc = ? AND deleted = 0 ORDER BY seq`, name)
	if err != nil {
		return loadedDoc{}, fmt.Errorf("memory: sql store load %s: %w", name, err)
	}
	defer rows.Close()
	out := loadedDoc{Doc: d}
	for rows.Next() {
		var r entryRow
		var kind, lines string
		e := &r.entry
		if err := rows.Scan(&r.rowid, &e.ID, &e.Seq, &kind, &lines, &e.Date, &r.version); err != nil {
			return loadedDoc{}, fmt.Errorf("memory: sql store load %s: %w", name, err)
		}
		e.Kind, e.Lines, e.Row = kindOf(kind), strings.Split(lines, "\n"), r.rowid
		out.Entries = append(out.Entries, *e)
		out.rows = append(out.rows, r)
	}
	return out, rows.Err()
}

func splitOrNil(s sql.NullString) []string {
	if !s.Valid {
		return nil
	}
	return strings.Split(s.String, "\n")
}

func kindOf(name string) memory.Kind {
	for k, n := range kindNames {
		if n == name {
			return k
		}
	}
	return memory.KindBullet
}

// writeBank stores every bank and archive/ doc that differs from its rows: kept entries bump version only when changed.
func writeBank(ctx context.Context, tx *sql.Tx, st bankState, next map[string]memory.Doc) error {
	names := memory.BankFiles()
	var archives []string
	for name := range next {
		if strings.HasPrefix(name, "archive/") {
			archives = append(archives, name)
		}
	}
	slices.Sort(archives)
	for _, name := range append(names, archives...) {
		if err := writeDoc(ctx, tx, name, st, next[name]); err != nil {
			return fmt.Errorf("memory: sql store write %s: %w", name, err)
		}
	}
	return nil
}

func writeDoc(ctx context.Context, tx *sql.Tx, name string, st bankState, now memory.Doc) error {
	old := st.rows[name]
	prior, next := st.docs[name].Render(), now.Render()
	if string(prior) == string(next) {
		return nil
	}
	if err := putDocRow(ctx, tx, name, now, len(next) < len(prior) || len(now.Entries) < len(old)); err != nil {
		return err
	}
	// free every seq first: the (doc, seq) index is unique and entries move
	if err := parkDocRows(ctx, tx, name); err != nil {
		return err
	}
	kept := map[int64]bool{}
	for i, e := range now.Entries {
		kept[e.Row] = true
		if err := writeEntry(ctx, tx, slot{name, i, e.Row}, e); err != nil {
			return err
		}
	}
	for _, r := range old {
		if !kept[r.rowid] {
			if _, err := tx.ExecContext(ctx, `UPDATE entries SET deleted = 1, version = version + 1 WHERE rowid = ?`, r.rowid); err != nil {
				return err
			}
		}
	}
	return nil
}

// putDocRow upserts name's docs row; an archive only grows, so a shrinking write refuses rather than drop stored text.
func putDocRow(ctx context.Context, tx *sql.Tx, name string, now memory.Doc, shrinks bool) error {
	kind := "bank"
	if strings.HasPrefix(name, "archive/") {
		if shrinks {
			return errors.New("archive doc would shrink")
		}
		kind = "archive"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO docs(path, kind, header, hidden, grammar, frontmatter)
		VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT(path) DO UPDATE SET header = excluded.header,
		hidden = excluded.hidden, frontmatter = excluded.frontmatter`,
		name, kind, now.Header, joinedOrNil(now.Hidden, len(now.Hidden) == 0), grammarNames[now.Grammar],
		joinedOrNil(now.Front, now.Front == nil))
	return err
}

// slot is where an entry lands: its doc, its position, and the row it keeps (0 for a new row).
type slot struct {
	doc   string
	seq   int
	rowid int64
}

// writeEntry updates the kept row (version +1 when its lines changed) or inserts a new one.
func writeEntry(ctx context.Context, tx *sql.Tx, at slot, e memory.DocEntry) error {
	lines := strings.Join(e.Lines, "\n")
	if at.rowid == 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO entries(doc, id, seq, kind, lines, date, area, version)
			VALUES(?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(version), 0) + 1 FROM entries))`,
			at.doc, e.ID, at.seq, kindNames[e.Kind], lines, e.Date, deriveArea(lines))
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE entries SET id = ?, seq = ?, kind = ?, date = ?, area = ?,
		version = version + (lines <> ?), lines = ? WHERE rowid = ?`,
		e.ID, at.seq, kindNames[e.Kind], e.Date, deriveArea(lines), lines, lines, at.rowid)
	return err
}
