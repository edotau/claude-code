package bank

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// ReindexStats says what one pass over the notes directory did.
type ReindexStats struct {
	Scanned int           `json:"scanned"`
	Changed int           `json:"changed"`
	Moved   int           `json:"moved"`
	Removed int           `json:"removed"`
	Busy    bool          `json:"busy,omitempty"` // another writer held the bank until the context ended; nothing changed
	Elapsed time.Duration `json:"elapsed"`
}

// stmt is one statement of a note's index write.
type stmt struct {
	q    string
	args []any
}

// docStat is the stored fingerprint of one indexed file.
type docStat struct {
	size, modNS int64
}

// errBusy says the bank lock stayed held until the caller's context ended.
var errBusy = errors.New("bank: another writer holds the bank")

// Reindex brings the database in line with the files: only files whose size or mtime changed are re-read.
// It holds the bank lock from before the scan to after the write; if the context ends while another writer holds
// it, Reindex returns Busy stats and a nil error without touching anything.
func (s *Store) Reindex(ctx context.Context) (ReindexStats, error) {
	release, err := lockBank(ctx, s.lockPath)
	if errors.Is(err, errBusy) {
		return ReindexStats{Busy: true}, nil
	}
	if err != nil {
		return ReindexStats{}, err
	}
	defer release()
	return s.reindexHeld(ctx)
}

// reindexHeld is one scan and write pass; the caller holds the bank lock.
func (s *Store) reindexHeld(ctx context.Context) (ReindexStats, error) {
	start := s.now()
	have, err := s.cachedStats(ctx)
	if err != nil {
		return ReindexStats{}, err
	}
	changed, seen, scanned, err := s.scanNotes(have)
	if err != nil {
		return ReindexStats{}, fmt.Errorf("bank: walk %s: %w", s.dir, err)
	}
	stats := ReindexStats{Scanned: scanned, Changed: len(changed)}
	err = ctx.Err()
	if len(changed) != 0 || scanned != len(have) {
		if seen == nil {
			seen = s.collectSeenPaths()
		}
		err = sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
			return s.applyIndex(ctx, tx, have, seen, changed, &stats)
		})
		s.invalidateStatCache()
	}
	if err == nil && stats.Changed+stats.Moved+stats.Removed > checkpointAfter {
		_, err = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	stats.Elapsed = s.now().Sub(start)
	return stats, err
}

func (s *Store) cachedStats(ctx context.Context) (map[string]docStat, error) {
	var ver int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&ver); err == nil && ver != 0 {
		s.statMu.Lock()
		if s.statHave != nil && s.statVer == ver {
			cached := s.statHave
			s.statMu.Unlock()
			return cached, nil
		}
		s.statMu.Unlock()
	}
	have, err := s.loadStats(ctx)
	if err != nil {
		return nil, err
	}
	if ver != 0 {
		s.statMu.Lock()
		s.statVer, s.statHave = ver, have
		s.statMu.Unlock()
	}
	return have, nil
}

func (s *Store) invalidateStatCache() {
	s.statMu.Lock()
	s.statVer = 0
	s.statHave = nil
	s.statMu.Unlock()
}

// scanNotes checks metadata so same-size edits still invalidate without allocating seen on clean runs.
func (s *Store) scanNotes(have map[string]docStat) ([]indexed, map[string]bool, int, error) {
	var changed []indexed
	var seen map[string]bool
	scanned := 0
	visit := func(rel string, info fs.FileInfo) error {
		scanned++
		if old, ok := have[rel]; ok && old.size == info.Size() && old.modNS == info.ModTime().UnixNano() {
			return nil
		}
		raw, err := os.ReadFile(s.abs(rel))
		if err != nil {
			return err
		}
		changed = append(changed, parseNote(rel, raw, info))
		return nil
	}
	err := fsx.Walk(s.dir, []string{"archive", "worktrees"}, func(rel string, d fs.DirEntry) error {
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "plans" || strings.HasPrefix(rel, "reports/") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".md") || isIndexFile(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return visit(rel, info)
	})
	if errors.Is(err, fs.ErrNotExist) {
		if _, statErr := os.Stat(s.dir); errors.Is(statErr, fs.ErrNotExist) {
			err = nil
		}
	}
	for _, rel := range planHandoffs(s.dir) {
		if err != nil {
			break
		}
		info, statErr := os.Stat(s.abs(rel))
		if statErr != nil {
			continue
		}
		err = visit(rel, info)
	}
	return changed, seen, scanned, err
}

func (s *Store) collectSeenPaths() map[string]bool {
	seen := make(map[string]bool, 64)
	_ = fsx.Walk(s.dir, []string{"archive", "worktrees"}, func(rel string, d fs.DirEntry) error {
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "plans" || strings.HasPrefix(rel, "reports/") {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(rel, ".md") && !isIndexFile(rel) {
			seen[rel] = true
		}
		return nil
	})
	for _, rel := range planHandoffs(s.dir) {
		seen[rel] = true
	}
	return seen
}

// syncPathsHeld updates only paths touched by Apply, avoiding a full directory walk on single-note writes.
func (s *Store) syncPathsHeld(ctx context.Context, paths []string) (ReindexStats, error) {
	start := s.now()
	seen := make(map[string]bool, len(paths))
	var toUpsert []indexed
	var toDelete []string
	for _, rel := range paths {
		if seen[rel] || isIndexFile(rel) {
			continue
		}
		seen[rel] = true
		abs := s.abs(rel)
		info, err := os.Stat(abs)
		if errors.Is(err, os.ErrNotExist) {
			toDelete = append(toDelete, rel)
			continue
		}
		if err != nil {
			return ReindexStats{}, fmt.Errorf("bank: stat %s: %w", rel, err)
		}
		raw, err := os.ReadFile(abs)
		if err != nil {
			return ReindexStats{}, fmt.Errorf("bank: read %s: %w", rel, err)
		}
		toUpsert = append(toUpsert, parseNote(rel, raw, info))
	}
	stats := ReindexStats{Scanned: len(seen), Changed: len(toUpsert), Removed: len(toDelete)}
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, p := range toDelete {
			if err := deleteDoc(ctx, tx, p); err != nil {
				return err
			}
		}
		for _, n := range toUpsert {
			if err := s.upsertDoc(ctx, tx, n); err != nil {
				return err
			}
		}
		return nil
	})
	s.invalidateStatCache()
	stats.Elapsed = s.now().Sub(start)
	return stats, err
}

// checkpointAfter is how many changed files make a pass fold its write-ahead log back into the database.
const checkpointAfter = 100

// loadStats reads every indexed file's fingerprint.
func (s *Store) loadStats(ctx context.Context) (map[string]docStat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, size, mod_ns FROM docs`)
	if err != nil {
		return nil, fmt.Errorf("bank: read docs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]docStat{}
	var p string
	var st docStat
	for rows.Next() {
		if err := rows.Scan(&p, &st.size, &st.modNS); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

// applyIndex renames moved files (same bytes, new path), drops vanished ones and upserts the changed ones.
func (s *Store) applyIndex(ctx context.Context, tx *sql.Tx, have map[string]docStat, seen map[string]bool,
	changed []indexed, stats *ReindexStats) error {
	gone, err := missingHashes(ctx, tx, have, seen)
	if err != nil {
		return err
	}
	for _, n := range changed {
		olds := gone[n.Hash]
		if _, known := have[n.Path]; known || len(olds) == 0 {
			continue
		}
		old := olds[0]
		if _, err := tx.ExecContext(ctx, `UPDATE docs SET path = ? WHERE path = ?`, n.Path, old); err != nil {
			return fmt.Errorf("bank: move %s: %w", old, err)
		}
		gone[n.Hash] = olds[1:]
		stats.Moved++
	}
	for _, olds := range gone {
		for _, p := range olds {
			if err := deleteDoc(ctx, tx, p); err != nil {
				return err
			}
			stats.Removed++
		}
	}
	for _, n := range changed {
		if err := s.upsertDoc(ctx, tx, n); err != nil {
			return err
		}
	}
	return nil
}

// missingHashes only reads hashes for vanished paths because unchanged files cannot be moves.
func missingHashes(ctx context.Context, tx *sql.Tx, have map[string]docStat, seen map[string]bool) (map[string][]string, error) {
	gone := make(map[string][]string)
	var query *sql.Stmt
	for p := range have {
		if seen[p] {
			continue
		}
		if query == nil {
			var err error
			query, err = tx.PrepareContext(ctx, `SELECT hash FROM docs WHERE path = ?`)
			if err != nil {
				return nil, err
			}
			defer func() { _ = query.Close() }()
		}
		var hash string
		if err := query.QueryRowContext(ctx, p).Scan(&hash); err != nil {
			return nil, err
		}
		gone[hash] = append(gone[hash], p)
	}
	return gone, nil
}

// deleteDoc removes a note's rows; links and scopes follow by cascade.
func deleteDoc(ctx context.Context, tx *sql.Tx, p string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM docs_fts WHERE rowid = (SELECT id FROM docs WHERE path = ?)`, p); err != nil {
		return fmt.Errorf("bank: drop text of %s: %w", p, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM docs WHERE path = ?`, p); err != nil {
		return fmt.Errorf("bank: drop %s: %w", p, err)
	}
	return nil
}

// upsertDoc writes one file's row and, unless it is a record, its search text, links and frontmatter scopes;
// scopes from other sources stay, except a working-directory repo guess once the frontmatter names a repo.
func (s *Store) upsertDoc(ctx context.Context, tx *sql.Tx, n indexed) error {
	f := n.Frontmatter
	pinned := f.Extra[pinnedKey] == "true"
	_, err := tx.ExecContext(ctx, `INSERT INTO docs(path, name, description, type, pinned, kind, hash, size, mod_ns, indexed_at)
		VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(path) DO UPDATE SET name=excluded.name, description=excluded.description,
		type=excluded.type, pinned=excluded.pinned, kind=excluded.kind, hash=excluded.hash, size=excluded.size, mod_ns=excluded.mod_ns,
		indexed_at=excluded.indexed_at`,
		n.Path, f.Name, f.Description, string(f.Type), pinned, n.kind, n.Hash, n.Size, n.ModTime.UnixNano(), s.stamp())
	if err != nil {
		return fmt.Errorf("bank: index %s: %w", n.Path, err)
	}
	stmts := make([]stmt, 0, 5+len(n.CodeLinks)+len(n.WikiLinks)+len(n.Scopes))
	stmts = append(stmts,
		stmt{`DELETE FROM docs_fts WHERE rowid = (SELECT id FROM docs WHERE path = ?)`, []any{n.Path}},
		stmt{`DELETE FROM links WHERE doc = ? AND source = 'note'`, []any{n.Path}},
		stmt{`DELETE FROM doc_scopes WHERE doc = ? AND source = 'frontmatter'`, []any{n.Path}})
	if f.Repo != "" { // the note names its repo, so the guess taken from a session's working directory is dropped
		stmts = append(stmts, stmt{
			`DELETE FROM doc_scopes WHERE doc = ? AND scope_kind = 'repo' AND source = 'cwd'`, []any{n.Path}})
	}
	if n.kind != kindRecord {
		stmts = append(stmts, stmt{
			`INSERT INTO docs_fts(rowid, name, description, body) SELECT id, ?, ?, ? FROM docs WHERE path = ?`,
			[]any{f.Name, f.Description, n.Body, n.Path}})
	}
	for _, l := range n.CodeLinks {
		stmts = append(stmts, stmt{`INSERT OR IGNORE INTO links(doc, kind, target, line) VALUES(?,?,?,?)`,
			[]any{n.Path, string(l.Kind), l.Target, l.Line}})
	}
	for _, w := range n.WikiLinks {
		stmts = append(stmts, stmt{`INSERT OR IGNORE INTO links(doc, kind, target) VALUES(?, 'note', ?)`,
			[]any{n.Path, w}})
	}
	for _, sc := range n.Scopes {
		stmts = append(stmts, stmt{
			`INSERT OR IGNORE INTO doc_scopes(doc, scope_kind, scope_val, source, at) VALUES(?,?,?,?,?)`,
			[]any{n.Path, string(sc.Kind), sc.Value, sc.Source, s.stamp()}})
	}
	for _, st := range stmts {
		if _, err := tx.ExecContext(ctx, st.q, st.args...); err != nil {
			return fmt.Errorf("bank: index %s: %w", n.Path, err)
		}
	}
	return nil
}

// SetScope records a repo, project, keyword or category for a note from a source other than its frontmatter.
func (s *Store) SetScope(ctx context.Context, sc memo.DocScope) error {
	if !sc.IsValid() || sc.Kind == memo.ScopeGlobal {
		return fmt.Errorf("bank: scope needs a doc, a kind of repo, project, keyword or category, and a value")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO doc_scopes(doc, scope_kind, scope_val, source, at) VALUES(?,?,?,?,?)
		ON CONFLICT(doc, scope_kind, scope_val) DO UPDATE SET source = excluded.source, at = excluded.at`,
		string(sc.DocID), string(sc.Kind), sc.Value, sc.Source, s.stamp())
	if err != nil {
		return fmt.Errorf("bank: set scope on %s: %w", sc.DocID, err)
	}
	return nil
}
