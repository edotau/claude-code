package bank

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

// CheckStale reports citations that no longer resolve without mutating the db; MarkStale persists the flags.
func (s *Store) CheckStale(ctx context.Context, resolver graph.Resolver, root string) ([]memo.StaleLink, error) {
	names, err := s.noteNames(ctx)
	if err != nil {
		return nil, err
	}
	docRepos, err := s.loadDocRepoScopes(ctx)
	if err != nil {
		return nil, err
	}
	repo := repoScopeFor(root)
	all, err := s.loadAllLinks(ctx)
	if err != nil {
		return nil, err
	}
	inRepo := func(l memo.StaleLink) bool { return repo == "" || slices.Contains(docRepos[l.Path], repo) }
	missing, err := missingCode(ctx, resolver, root, all, inRepo)
	if err != nil {
		return nil, err
	}
	var stale []memo.StaleLink
	for _, l := range all {
		reason := ""
		switch {
		case l.Ref.Kind == memo.LinkNote:
			reason = noteStaleReason(names, l.Ref.Target)
		case l.Ref.Kind.IsCode() && inRepo(l) && missing[l.Ref.String()]:
			reason = "not in the code graph"
		}
		if reason != "" {
			l.Reason, l.Ref.Stale, l.Ref.Reason = reason, true, reason
			stale = append(stale, l)
		}
	}
	return stale, nil
}

// missingCode resolves each distinct code citation once, in one batch when the resolver offers it.
func missingCode(
	ctx context.Context, resolver graph.Resolver, root string, links []memo.StaleLink, inRepo func(memo.StaleLink) bool,
) (map[string]bool, error) {
	if resolver == nil {
		return nil, nil
	}
	missing := map[string]bool{}
	var refs []memo.LinkRef
	for _, l := range links {
		key := l.Ref.String()
		if _, seen := missing[key]; seen || !l.Ref.Kind.IsCode() || !inRepo(l) {
			continue
		}
		missing[key] = false
		refs = append(refs, l.Ref)
	}
	found, err := resolveCode(ctx, resolver, root, refs)
	if err != nil {
		return nil, err
	}
	for i, ref := range refs {
		missing[ref.String()] = !found[i] && !fileOnDisk(root, ref)
	}
	return missing, nil
}

// resolveCode falls back to one lookup per reference when the resolver has no batch form or its batch fails.
func resolveCode(ctx context.Context, resolver graph.Resolver, root string, refs []memo.LinkRef) ([]bool, error) {
	if batch, ok := resolver.(graph.BatchResolver); ok {
		keys := make([]string, len(refs))
		for i, ref := range refs {
			keys[i] = ref.String()
		}
		if found, err := batch.ResolveEach(ctx, root, keys); err == nil {
			return found, nil
		}
	}
	return parallel.Map(ctx, 4, refs, func(c context.Context, ref memo.LinkRef) (bool, error) {
		_, ok := resolver.Resolve(c, root, ref.String())
		return ok, nil
	})
}

func (s *Store) loadAllLinks(ctx context.Context) ([]memo.StaleLink, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT doc, kind, target, line FROM links ORDER BY doc, kind, target`)
	if err != nil {
		return nil, fmt.Errorf("bank: read links: %w", err)
	}
	var all []memo.StaleLink
	for rows.Next() {
		var l memo.StaleLink
		var kind string
		if err := rows.Scan(&l.Path, &kind, &l.Ref.Target, &l.Line); err != nil {
			_ = rows.Close()
			return nil, err
		}
		l.DocID, l.Ref.Kind, l.Ref.SourceDoc, l.Ref.Line = memo.DocID(l.Path), memo.LinkKind(kind), memo.DocID(l.Path), l.Line
		all = append(all, l)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("bank: read links: %w", err)
	}
	return all, nil
}

func (s *Store) loadDocRepoScopes(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT doc, scope_val FROM doc_scopes WHERE scope_kind = 'repo'`)
	if err != nil {
		return nil, fmt.Errorf("bank: read repo scopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var doc, val string
		if err := rows.Scan(&doc, &val); err != nil {
			return nil, err
		}
		out[doc] = append(out[doc], val)
	}
	return out, rows.Err()
}

func repoScopeFor(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	if r, err := paths.RepoRoot(root); err == nil {
		return paths.RepoName(r)
	}
	return ""
}

// MarkStale checks every citation and persists stale flags onto link rows; requires a read-write store.
func (s *Store) MarkStale(ctx context.Context, resolver graph.Resolver, root string) ([]memo.StaleLink, error) {
	if err := s.requireWritable(); err != nil {
		return nil, err
	}
	release, err := lockBank(ctx, s.lockPath)
	if err != nil {
		return nil, err
	}
	defer release()
	stale, err := s.CheckStale(ctx, resolver, root)
	if err != nil {
		return nil, err
	}
	repo := repoScopeFor(root)
	if resolver != nil && repo == "" {
		return stale, s.markStale(ctx, noteLinks(stale), false, "")
	}
	return stale, s.markStale(ctx, stale, resolver != nil, repo)
}

// noteLinks keeps the note citations: code marks from a root outside any repository cannot be scoped, so none persist.
func noteLinks(stale []memo.StaleLink) []memo.StaleLink {
	var out []memo.StaleLink
	for _, l := range stale {
		if l.Ref.Kind == memo.LinkNote {
			out = append(out, l)
		}
	}
	return out
}

// StaleCount is how many citations the last CheckStale marked; it only reads, so it works on a read-only store.
func (s *Store) StaleCount(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM links WHERE stale = 1`).Scan(&n); err != nil {
		return 0, fmt.Errorf("bank: count stale links: %w", err)
	}
	return n, nil
}

// RepoStaleCount counts active notes in repo that have at least one stale citation, using partial indexes directly.
func (s *Store) RepoStaleCount(ctx context.Context, repo string) (int, error) {
	if repo == "" {
		return 0, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(DISTINCT ds.doc)
		FROM doc_scopes ds
		JOIN docs d ON d.path = ds.doc AND d.kind = 'note'
		JOIN links l ON l.doc = ds.doc AND l.stale = 1
		WHERE ds.scope_kind = 'repo' AND ds.scope_val = ?`, repo).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("bank: count stale repo notes: %w", err)
	}
	return n, nil
}

// noteStaleReason returns why a note link does not resolve, or "" when a note has that name or path.
func noteStaleReason(names map[string]bool, target string) string {
	if names[target] || names[strings.TrimSuffix(path.Base(target), ".md")] {
		return ""
	}
	return "no note has this name or path"
}

// fileOnDisk reports a file: citation whose target exists under root, for files the code graph does not index.
func fileOnDisk(root string, ref memo.LinkRef) bool {
	if ref.Kind != memo.LinkFile || root == "" || ref.Target == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(ref.Target)))
	return err == nil
}

// noteNames is every way a note link may name a note: its path, its name and its file stem.
func (s *Store) noteNames(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, name FROM docs`)
	if err != nil {
		return nil, fmt.Errorf("bank: read note names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var p, name string
		if err := rows.Scan(&p, &name); err != nil {
			return nil, err
		}
		out[p], out[name], out[strings.TrimSuffix(path.Base(p), ".md")] = true, true, true
	}
	return out, rows.Err()
}

// markStale persists stale flags while keeping other repos' code marks intact (and all code marks if resolver is nil).
func (s *Store) markStale(ctx context.Context, stale []memo.StaleLink, hasResolver bool, repo string) error {
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE links SET stale = 0, reason = '' WHERE stale = 1 AND kind = 'note'`); err != nil {
			return fmt.Errorf("bank: clear stale note marks: %w", err)
		}
		if hasResolver {
			var err error
			if repo == "" {
				_, err = tx.ExecContext(ctx, `UPDATE links SET stale = 0, reason = '' WHERE stale = 1 AND kind IN ('pkg','file','sym')`)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE links SET stale = 0, reason = ''
					WHERE stale = 1 AND kind IN ('pkg','file','sym')
					  AND doc IN (SELECT doc FROM doc_scopes WHERE scope_kind = 'repo' AND scope_val = ?)`, repo)
			}
			if err != nil {
				return fmt.Errorf("bank: clear stale code marks: %w", err)
			}
		}
		for _, l := range stale {
			_, err := tx.ExecContext(ctx, `UPDATE links SET stale = 1, reason = ? WHERE doc = ? AND kind = ? AND target = ?`,
				l.Reason, l.Path, string(l.Ref.Kind), l.Ref.Target)
			if err != nil {
				return fmt.Errorf("bank: mark %s stale: %w", l.Ref.String(), err)
			}
		}
		return nil
	})
}

// NotesFor returns the notes that cite any of the graph nodes, for a code query that asks for notes beside its hits.
func (s *Store) NotesFor(ctx context.Context, refs []graph.NodeID) ([]memo.IndexRow, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	args := make([]any, len(refs))
	for i, r := range refs {
		args[i] = string(r)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT d.path, d.name, d.description, d.type FROM links l
		JOIN docs d ON d.path = l.doc WHERE d.kind = 'note' AND l.kind IN ('pkg','file','sym') AND l.kind || ':' || l.target IN (`+
		marks(len(refs))+`) ORDER BY d.pinned DESC, d.mod_ns DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: notes for code: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []memo.IndexRow
	for rows.Next() {
		var row memo.IndexRow
		var typ string
		if err := rows.Scan(&row.Path, &row.Name, &row.Description, &typ); err != nil {
			return nil, err
		}
		row.Type = memo.NoteType(typ)
		out = append(out, row)
	}
	return out, rows.Err()
}
