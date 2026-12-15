package bank

import (
	"context"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Reciprocal rank fusion: each ranking adds weight/(rrfK+rank). Recency only orders notes another ranking found.
const (
	rrfK         = 60.0
	lexLimit     = 30
	defaultLimit = 5
	maxTerms     = 24
	// recencyHalfLifeHours is 30 days, matching hotWindowDays; decay only reorders and never archives a note.
	recencyHalfLifeHours = 30 * 24
)

// candidate is one note gathered by any ranking, before fusion.
type candidate struct {
	hit      memo.RecallHit
	typ      memo.NoteType
	modNS    int64
	graph    int // summed direct link weights: sym 3, file 2, pkg 1
	neighbor int // 1-hop graph expansion edges from top recall seeds
	scope    int // summed scope weights: repo 2, project 2, keyword 1
}

type linkRow struct {
	doc    string
	kind   string
	target string
	line   int
}

type scopeRow struct {
	doc  string
	kind string
}

// Recall fuses keyword, code-link, scope and recency rankings; read-only and safe on the prompt path.
func (s *Store) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	res := memo.RecallResult{Request: req}
	weights := req.Weights.Effective()
	terms := queryTerms(req)
	inferred := memo.FeedbackCategory("").Infer(terms, req.ActivePaths, req.Repo)
	lexRows, linkRows, scopeRows, err := s.gatherRecallSignals(ctx, req, terms, weights)
	if err != nil {
		return res, err
	}
	cands, lex := mergeRecallSignals(lexRows, linkRows, scopeRows, len(terms) == 0)
	if weights.Semantic > 0 {
		for _, p := range req.SemanticHits {
			if p != "" {
				get(cands, p)
			}
		}
	}
	if weights.Graph > 0 && len(cands) > 0 {
		if err := s.expandNeighbors(ctx, cands, lex); err != nil {
			return res, err
		}
	}
	boost := weights.Scope > 0 && (len(terms) > 0 || len(req.ActivePaths) > 0 || req.Category.IsValid())
	dropped, err := s.finish(ctx, req, cands, boost, inferred)
	if err != nil {
		return res, err
	}
	if dropped > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("%d notes with stale code citations left out", dropped))
	}
	res.Hits = fuse(cands, lex, req.SemanticHits, weights, inferred)
	if err := s.fillSnippets(ctx, terms, lex, res.Hits, req); err != nil {
		return res, err
	}
	applyRecallBudget(&res, req)
	s.fillSectionSpans(res.Hits, terms, req.Query)
	return res, nil
}

// gatherRecallSignals runs enabled read-only queries sequentially on one SQLite connection to avoid goroutine/pool
// contention (microsecond local queries spend more time in mutex wakeups than query execution).
func (s *Store) gatherRecallSignals(
	ctx context.Context, req memo.RecallRequest, terms []string, w memo.RecallWeights,
) (lexRows []string, linkRows []linkRow, scopeRows []scopeRow, err error) {
	if w.Lex > 0 && len(terms) > 0 {
		if lexRows, err = s.lexical(ctx, terms); err != nil {
			return nil, nil, nil, err
		}
	}
	if w.Graph > 0 {
		if refs := codeRefs(req); len(refs) > 0 {
			if linkRows, err = s.byLinks(ctx, refs); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	if w.Scope > 0 {
		// When query terms exist, repo/project/inferred-category boosts are folded into finish() over the candidate set.
		if len(terms) > 0 {
			if scopeRows, err = s.byKeywordScopes(ctx, terms, req.Category); err != nil {
				return nil, nil, nil, err
			}
		} else if req.Repo != "" || req.Project != "" || req.Category.IsValid() {
			if scopeRows, err = s.byScopes(ctx, req, nil); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	return lexRows, linkRows, scopeRows, nil
}

func mergeRecallSignals(
	lex []string, linkRows []linkRow, scopeRows []scopeRow, noTerms bool,
) (map[string]*candidate, []string) {
	cands := make(map[string]*candidate, len(lex)+len(linkRows)+len(scopeRows))
	for _, p := range lex {
		get(cands, p)
	}
	weight := map[string]int{"sym": 3, "file": 2, "pkg": 1}
	for _, r := range linkRows {
		c := get(cands, r.doc)
		c.graph += weight[r.kind]
		c.hit.MatchedLinks = append(c.hit.MatchedLinks,
			memo.LinkRef{Kind: memo.LinkKind(r.kind), Target: r.target, SourceDoc: memo.DocID(r.doc), Line: r.line})
	}
	for _, r := range scopeRows {
		switch r.kind {
		case "keyword":
			get(cands, r.doc).scope++
		case "category":
			get(cands, r.doc).scope += 3
		default:
			if _, found := cands[r.doc]; found || noTerms {
				get(cands, r.doc).scope += 2
			}
		}
	}
	return cands, lex
}

// applyRecallBudget enforces Limit, MaxBytes, and MaxTokens (~4 chars/token), skipping oversize hits to keep filling.
func applyRecallBudget(res *memo.RecallResult, req memo.RecallRequest) {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	res.TotalBytes = 0
	res.EstimatedTokens = 0
	res.Truncated = false
	kept := make([]memo.RecallHit, 0, min(limit, len(res.Hits)))
	for _, h := range res.Hits {
		if len(kept) >= limit {
			res.Truncated = true
			break
		}
		size := len(h.Path) + len(h.Name) + len(h.Description) + len(h.Snippet)
		tok := (size + 3) / 4
		if (req.MaxBytes > 0 && res.TotalBytes+size > req.MaxBytes) ||
			(req.MaxTokens > 0 && res.EstimatedTokens+tok > req.MaxTokens) {
			res.Truncated = true
			continue
		}
		kept = append(kept, h)
		res.TotalBytes += size
		res.EstimatedTokens += tok
	}
	res.Hits = kept
}

// queryTerms lowercases and dedupes the query and keyword words, dropping one-letter tokens.
func queryTerms(req memo.RecallRequest) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range textx.Tokenize(req.Query + " " + strings.Join(req.Keywords, " ")) {
		if len(t) > 1 && !seen[t] && len(out) < maxTerms {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// matchExpr is the FTS5 query for the terms: each one quoted, any of them matching.
func matchExpr(terms []string) string {
	quoted := make([]string, len(terms))
	for i, t := range terms {
		quoted[i] = `"` + t + `"`
	}
	return strings.Join(quoted, " OR ")
}

// lexical runs the BM25 query (name x3, description x2, body x1) and returns note paths in rank order.
func (s *Store) lexical(ctx context.Context, terms []string) ([]string, error) {
	if len(terms) == 0 {
		return nil, nil
	}
	// Sorting by rank inside FTS5 needs no outer sorter, and paths alone never read a note's body.
	rows, err := s.db.QueryContext(ctx, `SELECT d.path FROM docs_fts JOIN docs d ON d.id = docs_fts.rowid
		WHERE docs_fts MATCH ? AND rank MATCH 'bm25(3.0, 2.0, 1.0)' AND d.kind = 'note'
		ORDER BY rank LIMIT ?`, matchExpr(terms), lexLimit)
	if err != nil {
		return nil, fmt.Errorf("bank: keyword recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]string, 0, lexLimit)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// fillSnippets adds the matched excerpt to the keyword hits the budget can keep; snippet() tokenizes a whole note,
// so it runs for those few and not for every candidate.
func (s *Store) fillSnippets(
	ctx context.Context, terms, lex []string, hits []memo.RecallHit, req memo.RecallRequest,
) error {
	if req.MaxBytes == 0 && req.MaxTokens == 0 {
		limit := req.Limit
		if limit <= 0 {
			limit = defaultLimit
		}
		hits = hits[:min(limit, len(hits))]
	}
	at := make(map[string]int, len(hits))
	args := []any{matchExpr(terms)}
	for i, h := range hits {
		if slices.Contains(lex, h.Path) {
			at[h.Path] = i
			args = append(args, h.Path)
		}
	}
	if len(at) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.path, snippet(docs_fts, 2, '', '', ' … ', 24)
		FROM docs_fts JOIN docs d ON d.id = docs_fts.rowid
		WHERE docs_fts MATCH ? AND d.path IN (`+marks(len(at))+`)`, args...)
	if err != nil {
		return fmt.Errorf("bank: recall snippets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p, snip string
		if err := rows.Scan(&p, &snip); err != nil {
			return err
		}
		hits[at[p]].Snippet = strings.Join(strings.Fields(snip), " ")
	}
	return rows.Err()
}

// get returns the candidate for a path, creating it on first use.
func get(cands map[string]*candidate, p string) *candidate {
	c := cands[p]
	if c == nil {
		c = &candidate{hit: memo.RecallHit{DocID: memo.DocID(p), Path: p}}
		cands[p] = c
	}
	return c
}

// codeRefs lists the graph ids the request touches: each active file, its package, each symbol and its package.
func codeRefs(req memo.RecallRequest) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ref string) {
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	for _, p := range req.ActivePaths {
		p = path.Clean(strings.TrimPrefix(p, "./"))
		add("file:" + p)
		add("pkg:" + path.Dir(p))
	}
	for _, id := range req.ActiveSymbols {
		add(string(id))
		if id.Kind() == graph.NodeSymbol {
			if dot := strings.LastIndex(id.Value(), "."); dot > strings.LastIndex(id.Value(), "/") {
				add("pkg:" + id.Value()[:dot])
			}
		}
	}
	return out
}

// byLinks loads link rows for notes citing the active code; a symbol counts more than a file, a file more than a pkg.
func (s *Store) byLinks(ctx context.Context, refs []string) ([]linkRow, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	var clauses []string
	args := make([]any, 0, len(refs)*2)
	for _, r := range refs {
		kind, target, ok := strings.Cut(r, ":")
		if !ok || (kind != "pkg" && kind != "file" && kind != "sym") {
			continue
		}
		clauses = append(clauses, "(kind = ? AND target = ?)")
		args = append(args, kind, target)
	}
	if len(clauses) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT doc, kind, target, line FROM links WHERE `+
		strings.Join(clauses, " OR "), args...)
	if err != nil {
		return nil, fmt.Errorf("bank: code-link recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []linkRow
	for rows.Next() {
		var r linkRow
		if err := rows.Scan(&r.doc, &r.kind, &r.target, &r.line); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// marks returns n comma-separated SQL placeholders.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// byScopes loads scope rows for notes scoped to the active repo or project, or tagged with a query term.
func (s *Store) byScopes(ctx context.Context, req memo.RecallRequest, terms []string) ([]scopeRow, error) {
	var clauses []string
	var args []any
	if req.Repo != "" {
		clauses = append(clauses, "(scope_kind = 'repo' AND scope_val = ?)")
		args = append(args, req.Repo)
	}
	if req.Project != "" {
		clauses = append(clauses, "(scope_kind = 'project' AND scope_val = ?)")
		args = append(args, req.Project)
	}
	if req.Category.IsValid() {
		clauses = append(clauses, "(scope_kind = 'category' AND scope_val = ?)")
		args = append(args, string(req.Category))
	}
	if len(terms) > 0 {
		clauses = append(clauses, "(scope_kind = 'keyword' AND scope_val IN ("+marks(len(terms))+"))")
		for _, t := range terms {
			args = append(args, t)
		}
	}
	if len(clauses) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT doc, scope_kind FROM doc_scopes WHERE `+
		strings.Join(clauses, " OR "), args...)
	if err != nil {
		return nil, fmt.Errorf("bank: scope recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []scopeRow
	for rows.Next() {
		var r scopeRow
		if err := rows.Scan(&r.doc, &r.kind); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// byKeywordScopes loads keyword-matched (and optional explicit category) scope rows when query terms exist.
func (s *Store) byKeywordScopes(ctx context.Context, terms []string, category memo.FeedbackCategory) ([]scopeRow, error) {
	if len(terms) == 0 && !category.IsValid() {
		return nil, nil
	}
	var clauses []string
	var args []any
	if len(terms) > 0 {
		clauses = append(clauses, "(scope_kind = 'keyword' AND scope_val IN ("+marks(len(terms))+"))")
		for _, t := range terms {
			args = append(args, t)
		}
	}
	if category.IsValid() {
		clauses = append(clauses, "(scope_kind = 'category' AND scope_val = ?)")
		args = append(args, string(category))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT doc, scope_kind FROM doc_scopes WHERE `+
		strings.Join(clauses, " OR "), args...)
	if err != nil {
		return nil, fmt.Errorf("bank: keyword scope recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []scopeRow
	for rows.Next() {
		var r scopeRow
		if err := rows.Scan(&r.doc, &r.kind); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// finish fills candidate metadata and scope boosts, and drops foreign-repo, wrong-category, or stale notes.
func (s *Store) finish(
	ctx context.Context, req memo.RecallRequest, cands map[string]*candidate, boostScope bool, inferred []memo.FeedbackCategory,
) (stale int, err error) {
	if len(cands) == 0 {
		return 0, nil
	}
	query, args := finishQuery(req, cands, boostScope)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("bank: read recalled notes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	kept := make(map[string]bool, len(cands))
	for rows.Next() {
		var p, name, desc, typ, cat string
		var modNS, size int64
		var isStale, otherRepo, matchRepo, matchProj bool
		if err := rows.Scan(&p, &name, &desc, &typ, &cat, &modNS, &size, &isStale, &otherRepo, &matchRepo, &matchProj); err != nil {
			return 0, err
		}
		have := cands[p]
		have.hit.Name, have.hit.Description, have.typ, have.modNS, have.hit.Size, have.hit.Stale = name, desc, memo.NoteType(typ), modNS, size, isStale
		chosenCat, matchesExplicit := selectDocCategory(cat, req.Category, inferred)
		have.hit.Category = chosenCat
		kept[p] = true
		if (otherRepo && req.Repo != "") || (req.Category.IsValid() && !matchesExplicit) {
			delete(cands, p)
			continue
		}
		if isStale && !req.IncludeStale {
			delete(cands, p)
			stale++
			continue
		}
		if boostScope {
			have.scope += scopeBoost(req, matchRepo, matchProj) + categoryBoost(req.Category, inferred, have.hit.Category)
		}
	}
	for p := range cands {
		if !kept[p] {
			delete(cands, p) // a bank file reached through a link or a scope
		}
	}
	return stale, rows.Err()
}

func finishQuery(req memo.RecallRequest, cands map[string]*candidate, boostScope bool) (string, []any) {
	catExpr := `COALESCE((SELECT group_concat(scope_val, ',') FROM doc_scopes WHERE doc = d.path AND scope_kind = 'category'), '')`
	if !boostScope {
		args := make([]any, 0, len(cands)+1)
		args = append(args, req.Repo)
		for p := range cands {
			args = append(args, p)
		}
		return `SELECT d.path, d.name, d.description, d.type, ` + catExpr + `, d.mod_ns, d.size,
			EXISTS(SELECT 1 FROM links WHERE doc = d.path AND stale = 1),
			EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo')
			  AND NOT EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo' AND scope_val = ?),
			0, 0
			FROM docs d WHERE d.kind = 'note' AND d.path IN (` + marks(len(cands)) + `)`, args
	}
	args := make([]any, 0, len(cands)+3)
	args = append(args, req.Repo, req.Repo, req.Project)
	for p := range cands {
		args = append(args, p)
	}
	return `SELECT d.path, d.name, d.description, d.type, ` + catExpr + `, d.mod_ns, d.size,
		EXISTS(SELECT 1 FROM links WHERE doc = d.path AND stale = 1),
		EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo')
		  AND NOT EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo' AND scope_val = ?),
		EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo' AND scope_val = ?),
		EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'project' AND scope_val = ?)
		FROM docs d WHERE d.kind = 'note' AND d.path IN (` + marks(len(cands)) + `)`, args
}

func selectDocCategory(
	csv string, explicit memo.FeedbackCategory, inferred []memo.FeedbackCategory,
) (memo.FeedbackCategory, bool) {
	var cats []memo.FeedbackCategory
	for part := range strings.SplitSeq(csv, ",") {
		if c := memo.FeedbackCategory(strings.TrimSpace(part)); c.IsValid() {
			cats = append(cats, c)
		}
	}
	if explicit.IsValid() {
		if slices.Contains(cats, explicit) {
			return explicit, true
		}
		return "", false
	}
	for _, want := range inferred {
		if slices.Contains(cats, want) {
			return want, true
		}
	}
	if len(cats) > 0 {
		return cats[0], true
	}
	return "", true
}

func categoryBoost(explicit memo.FeedbackCategory, inferred []memo.FeedbackCategory, have memo.FeedbackCategory) int {
	if !have.IsValid() || explicit.IsValid() {
		return 0
	}
	if len(inferred) > 0 && have == inferred[0] {
		return 3
	}
	if len(inferred) > 1 && have == inferred[1] {
		return 2
	}
	return 0
}

func scopeBoost(req memo.RecallRequest, matchRepo, matchProj bool) int {
	n := 0
	if req.Repo != "" && matchRepo {
		n += 2
	}
	if req.Project != "" && matchProj {
		n += 2
	}
	return n
}

// fuse turns the recall rankings into one weighted RRF score per note and returns the hits best first.
func fuse(
	cands map[string]*candidate, lex, sem []string, w memo.RecallWeights, inferred []memo.FeedbackCategory,
) []memo.RecallHit {
	now := time.Now()
	all := make([]*candidate, 0, len(cands))
	for _, c := range cands {
		all = append(all, c)
	}
	rank := func(less func(a, b *candidate) bool, has func(*candidate) bool, set func(*candidate, float64)) {
		sort.SliceStable(all, func(i, j int) bool { return less(all[i], all[j]) })
		n := 0
		for _, c := range all {
			if has(c) {
				n++
				set(c, 1/(rrfK+float64(n)))
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].hit.Path < all[j].hit.Path })
	applySeedRanks(cands, lex, sem, w)
	rank(func(a, b *candidate) bool { return a.graph > b.graph }, func(c *candidate) bool { return c.graph > 0 },
		func(c *candidate, v float64) { c.hit.GraphScore = w.Graph * v })
	rank(func(a, b *candidate) bool { return a.neighbor > b.neighbor }, func(c *candidate) bool { return c.neighbor > 0 },
		func(c *candidate, v float64) { c.hit.GraphScore += 0.5 * w.Graph * v })
	rank(func(a, b *candidate) bool { return a.scope > b.scope }, func(c *candidate) bool { return c.scope > 0 },
		func(c *candidate, v float64) { c.hit.ScopeScore = w.Scope * v })
	rank(func(a, b *candidate) bool { return a.modNS > b.modNS }, func(*candidate) bool { return true },
		func(c *candidate, v float64) { c.hit.RecencyScore = w.Recency * v * recencyDecay(c.modNS, now) })
	hits := make([]memo.RecallHit, 0, len(all))
	for _, c := range all {
		sum := c.hit.LexScore + c.hit.GraphScore + c.hit.ScopeScore + c.hit.SemanticScore + c.hit.RecencyScore
		scale := typeScale(c.typ)
		if w.Scope > 0 {
			scale *= categoryScale(c.hit.Category, inferred)
		}
		c.hit.Score = sum * scale
		hits = append(hits, c.hit)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	return hits
}

func applySeedRanks(cands map[string]*candidate, lex, sem []string, w memo.RecallWeights) {
	for i, p := range lex {
		if c := cands[p]; c != nil {
			c.hit.LexScore = w.Lex / (rrfK + float64(i+1))
		}
	}
	if w.Semantic <= 0 {
		return
	}
	for i, p := range sem {
		if c := cands[p]; c != nil && c.hit.SemanticScore == 0 {
			c.hit.SemanticScore = w.Semantic / (rrfK + float64(i+1))
		}
	}
}

// categoryScale lifts feedback notes matching the query's inferred category above off-category neighbors.
func categoryScale(have memo.FeedbackCategory, inferred []memo.FeedbackCategory) float64 {
	if !have.IsValid() {
		return 1.0
	}
	if len(inferred) > 0 && have == inferred[0] {
		return 1.25
	}
	if len(inferred) > 1 && have == inferred[1] {
		return 1.12
	}
	return 1.0
}

// typeScale favors standing owner feedback and principles over ephemeral reports when scores are close.
func typeScale(t memo.NoteType) float64 {
	switch t {
	case memo.NoteFeedback, memo.NotePrinciple:
		return 1.15
	case memo.NoteReport:
		return 0.85
	default:
		return 1.0
	}
}

// SemanticRank ranks active notes in repo (plus Global) by semroute cosine similarity, keeping scores >= minCosine.
func (s *Store) SemanticRank(ctx context.Context, query, repo string, limit int, minCosine float64) ([]string, error) {
	if s == nil || s.sem == nil || strings.TrimSpace(query) == "" {
		return nil, nil
	}
	q := s.sem.Embed(query)
	if q == nil {
		return nil, nil
	}
	if minCosine <= 0 {
		minCosine = 0.52
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	rows, err := s.semanticDocRows(ctx, repo)
	if err != nil {
		return nil, err
	}
	var routes []semroute.Route
	for _, r := range rows {
		if vec := s.sem.Embed(r.text); vec != nil {
			routes = append(routes, semroute.Route{Key: r.path, Vec: vec})
		}
	}
	ranked := semroute.Rank(q, routes)
	out := make([]string, 0, min(limit, len(ranked)))
	for _, sc := range ranked {
		if sc.Score < minCosine || len(out) >= limit {
			break
		}
		out = append(out, sc.Key)
	}
	return out, nil
}

type semDocRow struct{ path, text string }

func (s *Store) semanticDocRows(ctx context.Context, repo string) ([]semDocRow, error) {
	q := `SELECT d.path, d.name, d.description FROM docs d WHERE d.kind = 'note' AND d.path NOT LIKE 'archive/%'`
	var args []any
	if repo != "" {
		q += ` AND (NOT EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo')
		  OR EXISTS(SELECT 1 FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo' AND scope_val = ?))`
		args = append(args, repo)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: semantic docs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []semDocRow
	for rows.Next() {
		var p, name, desc string
		if err := rows.Scan(&p, &name, &desc); err != nil {
			return nil, err
		}
		out = append(out, semDocRow{path: p, text: name + " " + desc})
	}
	return out, rows.Err()
}

// fillSectionSpans attaches the best-matching ## section heading and line span for multi-section or large notes.
func (s *Store) fillSectionSpans(hits []memo.RecallHit, terms []string, query string) {
	if s.dir == "" || (len(terms) == 0 && strings.TrimSpace(query) == "") {
		return
	}
	var qVec []float32
	if s.sem != nil && strings.TrimSpace(query) != "" {
		qVec = s.sem.Embed(query)
	}
	for i := range hits {
		h := &hits[i]
		if h.Size <= 4096 && !strings.HasPrefix(h.Path, "feedback/") &&
			!strings.HasPrefix(h.Path, "reports/") && !strings.HasPrefix(h.Path, "principles/") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(h.Path)))
		if err != nil {
			continue
		}
		h.Section, h.StartLine, h.EndLine = bestMarkdownSection(string(raw), terms, qVec, s.sem)
	}
}

type mdSection struct {
	heading    string
	start, end int
	body       string
}

func bestMarkdownSection(raw string, terms []string, qVec []float32, sem *semroute.Table) (string, int, int) {
	secs := splitMarkdownSections(raw)
	if len(secs) == 0 {
		return "", 0, 0
	}
	bestIdx, bestScore := -1, 0.0
	for i, sec := range secs {
		sc := scoreSectionMatch(sec, terms, qVec, sem)
		if sc > bestScore {
			bestIdx, bestScore = i, sc
		}
	}
	if bestIdx < 0 {
		return "", 0, 0
	}
	return secs[bestIdx].heading, secs[bestIdx].start, secs[bestIdx].end
}

func splitMarkdownSections(raw string) []mdSection {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var secs []mdSection
	var cur *mdSection
	var buf strings.Builder
	fenced := false
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if !fenced && (strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ")) {
			if cur != nil {
				cur.end, cur.body = i, buf.String()
				secs = append(secs, *cur)
				buf.Reset()
			}
			cur = &mdSection{heading: strings.TrimSpace(strings.TrimLeft(line, "# ")), start: i + 1}
		}
		if cur != nil {
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
	}
	if cur != nil {
		cur.end, cur.body = len(lines), buf.String()
		secs = append(secs, *cur)
	}
	return secs
}

func scoreSectionMatch(sec mdSection, terms []string, qVec []float32, sem *semroute.Table) float64 {
	low := strings.ToLower(sec.heading + "\n" + sec.body)
	score := 0.0
	for _, t := range terms {
		if strings.Contains(low, t) {
			score += 1.0
		}
	}
	if sem != nil && len(qVec) > 0 {
		excerpt := sec.heading + " " + textx.Truncate(sec.body, 400)
		if cos := semroute.Cosine(qVec, sem.Embed(excerpt)); cos >= 0.45 {
			score += cos * 2.5
		}
	}
	return score
}

// recencyDecay halves a note's recency weight every recencyHalfLifeHours of age; a future mtime counts as new.
func recencyDecay(modNS int64, now time.Time) float64 {
	hours := now.Sub(time.Unix(0, modNS)).Hours()
	if hours <= 0 {
		return 1
	}
	return math.Exp2(-hours / recencyHalfLifeHours)
}

// maxKeywords caps the prompt words sent to recall.
const maxKeywords = 16

// Keywords lowercases the text and keeps distinct words worth ranking by, in order of appearance.
func Keywords(text string) []string { return textx.Keywords(text, maxKeywords) }

// NoteText is one indexed document's content hash and its searchable name, description and body.
type NoteText struct {
	Hash string
	Text string
}

// NoteTexts returns the indexed text of each path that names a document, keyed by path; unknown paths are absent.
func (s *Store) NoteTexts(ctx context.Context, paths []string) (map[string]NoteText, error) {
	out := make(map[string]NoteText, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	args := make([]any, len(paths))
	for i, p := range paths {
		args[i] = p
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.path, d.hash, docs_fts.name, docs_fts.description, docs_fts.body
		FROM docs_fts JOIN docs d ON d.id = docs_fts.rowid WHERE d.path IN (?`+strings.Repeat(",?", len(paths)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("bank: read note texts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p, hash, name, desc, body string
		if err := rows.Scan(&p, &hash, &name, &desc, &body); err != nil {
			return nil, fmt.Errorf("bank: scan note text: %w", err)
		}
		out[p] = NoteText{Hash: hash, Text: strings.Join([]string{name, desc, body}, "\n")}
	}
	return out, rows.Err()
}
