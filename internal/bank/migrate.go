package bank

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

const linkSourceIndex = "index"

var (
	indexEntryRe = regexp.MustCompile(`^\s*[-*]\s+\[([^\]]+)\]\(([^)\s]+)\)(.*)$`)
	inlineLinkRe = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)\)`)
	repoPathRe   = regexp.MustCompile(`\b((?:internal|cmd|mods|src)/[A-Za-z0-9_./-]+)`)
	slugTokenRe  = regexp.MustCompile(`\b([a-z0-9]+(?:-[a-z0-9]+)+)\b`)
	repoHeadRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

var defaultIndexFiles = []string{"index.md", "catalog.md", IndexFile}

var structuralHeadings = map[string]bool{
	"global": true, "memory": true, "layout": true, "index": true,
	"bank": true, "pinned": true, "unresolved": true, "knowledge": true,
}

// MigrateOptions configures index-to-graph migration. Empty Files defaults to index.md, catalog.md, and MEMORY.md.
type MigrateOptions struct {
	Files      []string
	WriteIndex bool
}

// MigrateStats reports what MigrateIndices parsed and wrote into the memory graph.
type MigrateStats struct {
	FilesRead      int           `json:"files_read"`
	EntriesParsed  int           `json:"entries_parsed"`
	AliasesFound   int           `json:"aliases_found"`
	EdgesAdded     int           `json:"edges_added"`
	EdgesTotal     int           `json:"edges_total"`
	ScopesAdded    int           `json:"scopes_added"`
	IndexRewritten bool          `json:"index_rewritten,omitempty"`
	Busy           bool          `json:"busy,omitempty"`
	Elapsed        time.Duration `json:"elapsed"`
}

type graphEdgeKey struct {
	doc    string
	kind   string
	target string
}

type indexEntry struct {
	doc     string
	label   string
	anchor  string
	section string
	tail    string
}

type noteResolver struct {
	byPath map[string]string
	byName map[string]string
	byStem map[string]string
	alias  map[string]string
}

// MigrateIndices builds graph edges and scopes in memory.db from existing Markdown index files (index.md, catalog.md,
// MEMORY.md, or explicit opts.Files). Repeated runs with unchanged inputs perform zero writes.
func (s *Store) MigrateIndices(ctx context.Context, opts MigrateOptions) (MigrateStats, error) {
	if err := s.requireWritable(); err != nil {
		return MigrateStats{}, err
	}
	release, err := lockBank(ctx, s.lockPath)
	if errors.Is(err, errBusy) {
		return MigrateStats{Busy: true}, nil
	}
	if err != nil {
		return MigrateStats{}, err
	}
	defer release()
	return s.migrateIndicesHeld(ctx, opts)
}

func (s *Store) migrateIndicesHeld(ctx context.Context, opts MigrateOptions) (MigrateStats, error) {
	start := s.now()
	res, err := s.loadNoteResolver(ctx)
	if err != nil {
		return MigrateStats{}, err
	}
	files := opts.Files
	if len(files) == 0 {
		files = defaultIndexFiles
	}
	entries, filesRead, err := s.readIndexEntries(files, res)
	if err != nil {
		return MigrateStats{}, err
	}
	edges, scopes := deriveGraphFromEntries(entries, res)
	if err := s.repairAliasedLinks(ctx, res, edges); err != nil {
		return MigrateStats{}, err
	}
	stats := MigrateStats{
		FilesRead:     filesRead,
		EntriesParsed: len(entries),
		AliasesFound:  len(res.alias),
		EdgesTotal:    len(edges),
	}
	if err := s.applyMigration(ctx, edges, scopes, &stats); err != nil {
		return MigrateStats{}, err
	}
	if opts.WriteIndex && (stats.EdgesAdded > 0 || stats.ScopesAdded > 0) {
		if stats.IndexRewritten, err = s.writeIndexHeld(ctx, DefaultIndexRows); err != nil {
			return MigrateStats{}, err
		}
	}
	stats.Elapsed = s.now().Sub(start)
	return stats, nil
}

func (s *Store) loadNoteResolver(ctx context.Context) (*noteResolver, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, name FROM docs WHERE kind = 'note' ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("bank: load notes for migration: %w", err)
	}
	defer func() { _ = rows.Close() }()
	r := &noteResolver{
		byPath: map[string]string{}, byName: map[string]string{},
		byStem: map[string]string{}, alias: map[string]string{},
	}
	for rows.Next() {
		var p, name string
		if err := rows.Scan(&p, &name); err != nil {
			return nil, err
		}
		r.byPath[p] = p
		setPreferActive(r.byName, strings.ToLower(name), p)
		setPreferActive(r.byStem, strings.ToLower(strings.TrimSuffix(path.Base(p), ".md")), p)
	}
	return r, rows.Err()
}

func setPreferActive(m map[string]string, key, p string) {
	if key == "" {
		return
	}
	cur, ok := m[key]
	if !ok || (strings.HasPrefix(cur, "archive/") && !strings.HasPrefix(p, "archive/")) {
		m[key] = p
	}
}

func (r *noteResolver) resolve(raw string) string {
	clean, _ := splitIndexTarget(raw)
	if clean == "" {
		return ""
	}
	if p, ok := r.byPath[clean]; ok {
		return p
	}
	key := strings.ToLower(strings.TrimSuffix(clean, ".md"))
	for _, table := range []map[string]string{r.byName, r.byStem, r.alias} {
		if p, ok := table[key]; ok {
			return p
		}
	}
	base := strings.ToLower(strings.TrimSuffix(path.Base(clean), ".md"))
	for _, table := range []map[string]string{r.byName, r.byStem, r.alias} {
		if p, ok := table[base]; ok {
			return p
		}
	}
	return ""
}

func (r *noteResolver) addAlias(key, doc string) {
	k := strings.ToLower(strings.TrimSpace(key))
	if len(k) < 4 || k == strings.ToLower(strings.TrimSuffix(path.Base(doc), ".md")) {
		return
	}
	if _, exists := r.byName[k]; exists {
		return
	}
	setPreferActive(r.alias, k, doc)
}

func (s *Store) readIndexEntries(files []string, res *noteResolver) ([]indexEntry, int, error) {
	var entries []indexEntry
	filesRead := 0
	for _, f := range files {
		full := f
		if !filepath.IsAbs(full) {
			full = filepath.Join(s.dir, filepath.FromSlash(f))
		}
		raw, err := os.ReadFile(full)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("bank: read index %s: %w", f, err)
		}
		filesRead++
		entries = append(entries, parseIndexFile(string(raw), res)...)
	}
	return entries, filesRead, nil
}

func parseIndexFile(text string, res *noteResolver) []indexEntry {
	var out []indexEntry
	section := ""
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			section = repoHeading(strings.TrimSpace(strings.TrimPrefix(trimmed, "## ")))
			continue
		}
		m := indexEntryRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		label, rawTarget, tail := strings.TrimSpace(m[1]), strings.TrimSpace(m[2]), m[3]
		tail, _, _ = strings.Cut(tail, " → ") // strip generated RenderIndex graph suffix to avoid self-feeding loops
		clean, anchor := splitIndexTarget(rawTarget)
		doc := res.resolve(clean)
		if doc == "" {
			continue
		}
		if anchor != "" {
			res.addAlias(anchor, doc)
			if slug := slugifyLabel(label); slug != "" {
				res.addAlias(slug, doc)
			}
		}
		out = append(out, indexEntry{doc: doc, label: label, anchor: anchor, section: section, tail: tail})
	}
	return out
}

func splitIndexTarget(raw string) (clean, anchor string) {
	rawPath, frag, _ := strings.Cut(strings.TrimSpace(raw), "#")
	if rawPath == "" || strings.Contains(rawPath, "://") || strings.HasPrefix(rawPath, "/") {
		return "", ""
	}
	for strings.HasPrefix(rawPath, "../") {
		rawPath = strings.TrimPrefix(rawPath, "../")
	}
	rawPath = strings.TrimPrefix(rawPath, "./")
	rawPath = strings.TrimPrefix(rawPath, "memory/")
	return path.Clean(rawPath), strings.TrimSpace(frag)
}

func repoHeading(h string) string {
	if !repoHeadRe.MatchString(h) || structuralHeadings[strings.ToLower(h)] || strings.HasSuffix(h, ".md") {
		return ""
	}
	return h
}

func slugifyLabel(label string) string {
	low := strings.ToLower(strings.TrimSpace(label))
	if repoHeadRe.MatchString(low) && strings.Contains(low, "-") {
		return low
	}
	return ""
}

func deriveGraphFromEntries(entries []indexEntry, res *noteResolver) (map[graphEdgeKey]bool, []memo.DocScope) {
	edges := map[graphEdgeKey]bool{}
	seenScopes := map[string]bool{}
	var scopes []memo.DocScope
	addEdge := func(doc, kind, target string) {
		if doc != "" && target != "" && !(kind == string(memo.LinkNote) && target == doc) {
			edges[graphEdgeKey{doc: doc, kind: kind, target: target}] = true
		}
	}
	addScope := func(doc string, kind memo.ScopeKind, val string) {
		val = strings.TrimSpace(val)
		key := doc + "\x00" + string(kind) + "\x00" + val
		if val == "" || seenScopes[key] {
			return
		}
		seenScopes[key] = true
		scopes = append(scopes, memo.DocScope{DocID: memo.DocID(doc), Kind: kind, Value: val, Source: "reflect"})
	}
	for _, e := range entries {
		if e.section != "" {
			addScope(e.doc, memo.ScopeRepo, e.section)
		}
		if e.anchor != "" {
			addScope(e.doc, memo.ScopeKeyword, strings.ToLower(e.anchor))
		}
		extractTailEdges(e.doc, e.tail, res, addEdge)
	}
	return edges, scopes
}

func extractTailEdges(doc, tail string, res *noteResolver, add func(doc, kind, target string)) {
	for _, m := range inlineLinkRe.FindAllStringSubmatch(tail, -1) {
		if dst := res.resolve(m[1]); dst != "" {
			add(doc, string(memo.LinkNote), dst)
		}
	}
	for _, m := range wikiRe.FindAllStringSubmatch(tail, -1) {
		if dst := res.resolve(m[1]); dst != "" {
			add(doc, string(memo.LinkNote), dst)
		}
	}
	for _, m := range codeRe.FindAllStringSubmatch(tail, -1) {
		if l := linkOf(doc, m[1]+":"+m[2], 0); realRef(l) {
			add(doc, string(l.Kind), l.Target)
		}
	}
	for _, m := range repoPathRe.FindAllStringSubmatch(tail, -1) {
		p := strings.TrimRight(m[1], ".,;:")
		kind := string(memo.LinkPkg)
		if path.Ext(p) != "" {
			kind = string(memo.LinkFile)
		}
		add(doc, kind, p)
	}
	for _, m := range slugTokenRe.FindAllStringSubmatch(tail, -1) {
		if len(m[1]) >= 8 {
			if dst := res.resolve(m[1]); dst != "" {
				add(doc, string(memo.LinkNote), dst)
			}
		}
	}
}

func (s *Store) repairAliasedLinks(ctx context.Context, res *noteResolver, edges map[graphEdgeKey]bool) error {
	if len(res.alias) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT l.doc, l.target FROM links l
		JOIN docs src ON src.path = l.doc AND src.kind = 'note'
		WHERE l.kind = 'note' AND l.source = 'note'`)
	if err != nil {
		return fmt.Errorf("bank: read note links for alias repair: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var doc, target string
		if err := rows.Scan(&doc, &target); err != nil {
			return err
		}
		key := strings.ToLower(strings.TrimSuffix(target, ".md"))
		if dst, ok := res.alias[key]; ok && dst != doc {
			edges[graphEdgeKey{doc: doc, kind: string(memo.LinkNote), target: dst}] = true
		}
	}
	return rows.Err()
}

func (s *Store) applyMigration(ctx context.Context, edges map[graphEdgeKey]bool, scopes []memo.DocScope, stats *MigrateStats) error {
	noteEdges, err := s.loadEdgesBySource(ctx, "note")
	if err != nil {
		return err
	}
	for k := range noteEdges {
		delete(edges, k)
	}
	stats.EdgesTotal = len(edges)
	before, err := s.loadEdgesBySource(ctx, linkSourceIndex)
	if err != nil {
		return err
	}
	changed := len(before) != len(edges)
	for k := range edges {
		if !before[k] {
			stats.EdgesAdded++
			changed = true
		}
	}
	return sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		if changed {
			if err := replaceMigratedEdges(ctx, tx, edges); err != nil {
				return err
			}
		}
		added, err := insertMigratedScopes(ctx, tx, scopes, s.stamp())
		stats.ScopesAdded = added
		return err
	})
}

func (s *Store) loadEdgesBySource(ctx context.Context, source string) (map[graphEdgeKey]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT doc, kind, target FROM links WHERE source = ?`, source)
	if err != nil {
		return nil, fmt.Errorf("bank: load %s edges: %w", source, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[graphEdgeKey]bool{}
	for rows.Next() {
		var k graphEdgeKey
		if err := rows.Scan(&k.doc, &k.kind, &k.target); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

func replaceMigratedEdges(ctx context.Context, tx *sql.Tx, edges map[graphEdgeKey]bool) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE source = ?`, linkSourceIndex); err != nil {
		return fmt.Errorf("bank: clear migrated edges: %w", err)
	}
	sorted := make([]graphEdgeKey, 0, len(edges))
	for k := range edges {
		sorted = append(sorted, k)
	}
	slices.SortFunc(sorted, func(a, b graphEdgeKey) int {
		if a.doc != b.doc {
			return strings.Compare(a.doc, b.doc)
		}
		if a.kind != b.kind {
			return strings.Compare(a.kind, b.kind)
		}
		return strings.Compare(a.target, b.target)
	})
	for _, k := range sorted {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO links(doc, kind, target, line, source) VALUES(?,?,?,0,?)`,
			k.doc, k.kind, k.target, linkSourceIndex); err != nil {
			return fmt.Errorf("bank: insert migrated edge %s -> %s: %w", k.doc, k.target, err)
		}
	}
	return nil
}

func insertMigratedScopes(ctx context.Context, tx *sql.Tx, scopes []memo.DocScope, stamp string) (int, error) {
	added := 0
	for _, sc := range scopes {
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO doc_scopes(doc, scope_kind, scope_val, source, at) VALUES(?,?,?,?,?)`,
			string(sc.DocID), string(sc.Kind), sc.Value, sc.Source, stamp)
		if err != nil {
			return 0, fmt.Errorf("bank: insert migrated scope %s: %w", sc.DocID, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, nil
}
