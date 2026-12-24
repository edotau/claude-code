package bank

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Fusion: keyword and semantic scores scale by magnitude up to recallUnit; other signals add 1/(rrfK+rank) terms.
const (
	rrfK                 = 60.0
	recallUnit           = 1 / (rrfK + 1)
	lexLimit             = 30
	defaultLimit         = 5
	maxTerms             = 24
	recencyHalfLifeHours = 30 * 24
	embedWorkers         = 6
	semLimit             = 8
	semFloor             = 0.30
	semSpan              = 0.40
	neighborShare        = 0.25
	priorShare           = 0.5
	keywordShare         = 0.5
	fullQuery            = 1.2
	maxPassageNote       = 64 << 10
)

// candidate is one note gathered by any ranking, before fusion.
type candidate struct {
	hit      memo.RecallHit
	typ      memo.NoteType
	modNS    int64
	bm25     float64
	semRel   float64
	mask     uint32
	graph    int
	neighbor int
	scope    int
	seen     bool
}

type lexRow struct {
	path string
	bm25 float64
	mask uint32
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
	val  string
}

type semHit struct {
	path string
	cos  float64
}

// semSignal is the closest notes to the query plus what it takes to score any other note against it.
type semSignal struct {
	top   []semHit
	query []float32
	snap  *vecSnapshot
}

// recallSignals is what the read-only queries found for one request, before fusion.
type recallSignals struct {
	lex    []lexRow
	terms  termWeights
	links  []linkRow
	scopes []scopeRow
	sem    semSignal
}

// Recall fuses keyword, semantic, code-link, scope and recency signals; read-only and safe on the prompt path.
func (s *Store) Recall(ctx context.Context, req memo.RecallRequest) (memo.RecallResult, error) {
	res := memo.RecallResult{Request: req}
	weights := req.Weights.Effective()
	terms := queryTerms(req)
	inferred := memo.FeedbackCategory("").Infer(terms, req.ActivePaths, req.Repo)
	sig, err := s.gatherRecallSignals(ctx, req, terms, weights)
	if err != nil {
		return res, err
	}
	ranked := req.SemanticHits
	if weights.Semantic <= 0 {
		ranked = nil
	}
	cands, lex := mergeRecallSignals(sig, ranked, terms)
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
	res.Hits = fuse(cands, weights, inferred)
	if !req.NoSnippet {
		if err := s.fillSnippets(ctx, terms, res.Hits, req); err != nil {
			return res, err
		}
	}
	applyRecallBudget(&res, req)
	s.fillSectionSpans(res.Hits, terms, sig.terms)
	return res, nil
}

// gatherRecallSignals runs the enabled read-only recall queries sequentially on one SQLite connection.
func (s *Store) gatherRecallSignals(
	ctx context.Context, req memo.RecallRequest, terms []string, w memo.RecallWeights,
) (sig recallSignals, err error) {
	if w.Lex > 0 && len(terms) > 0 {
		if sig.lex, sig.terms, err = s.lexical(ctx, terms); err != nil {
			return sig, err
		}
	}
	if refs := codeRefs(req); w.Graph > 0 && len(refs) > 0 {
		if sig.links, err = s.byLinks(ctx, refs); err != nil {
			return sig, err
		}
	}
	if w.Scope > 0 {
		if sig.scopes, err = s.byScopes(ctx, req, terms); err != nil {
			return sig, err
		}
	}
	if w.Semantic > 0 && s.sem != nil && len(req.SemanticHits) == 0 && strings.TrimSpace(req.Query) != "" {
		sig.sem, err = s.semanticHits(ctx, req.Query, req.Repo)
	}
	return sig, err
}

// mergeRecallSignals gathers every signal's notes into candidates and returns the keyword paths in rank order.
func mergeRecallSignals(sig recallSignals, ranked, terms []string) (map[string]*candidate, []string) {
	cands := make(map[string]*candidate, len(sig.lex)+len(sig.links)+len(sig.scopes)+len(sig.sem.top))
	lex := make([]string, len(sig.lex))
	for i, r := range sig.lex {
		lex[i] = r.path
		c := get(cands, r.path)
		c.bm25, c.mask = r.bm25, r.mask
	}
	weight := map[string]int{"sym": 3, "file": 2, "pkg": 1}
	for _, r := range sig.links {
		c := get(cands, r.doc)
		c.graph += weight[r.kind]
		c.hit.MatchedLinks = append(c.hit.MatchedLinks,
			memo.LinkRef{Kind: memo.LinkKind(r.kind), Target: r.target, SourceDoc: memo.DocID(r.doc), Line: r.line})
	}
	mergeScopes(cands, sig.scopes, terms)
	for _, h := range sig.sem.top {
		get(cands, h.path).semRel = min(1, (h.cos-semFloor)/semSpan)
	}
	for i, p := range ranked {
		if p == "" {
			continue
		}
		if c := get(cands, p); c.semRel == 0 {
			c.semRel = max(0.1, 1-0.15*float64(i))
		}
	}
	for p, c := range cands {
		c.hit.Cosine = sig.sem.cosine(p)
		c.hit.Terms, c.hit.Coverage = sig.terms.share(c.mask)
	}
	return cands, lex
}

// mergeScopes adds scope counts; a keyword tag equal to a query term also counts as that term matched.
func mergeScopes(cands map[string]*candidate, scopes []scopeRow, terms []string) {
	for _, r := range scopes {
		switch r.kind {
		case "keyword":
			c := get(cands, r.doc)
			c.scope++
			if i := slices.Index(terms, r.val); i >= 0 {
				c.mask |= 1 << i
			}
		case "category":
			get(cands, r.doc).scope += 3
		default:
			if _, found := cands[r.doc]; found || len(terms) == 0 {
				get(cands, r.doc).scope += 2
			}
		}
	}
}

// termWeights is each query term's IDF and the least total weight a fully specified query carries.
type termWeights struct {
	idf   []float64
	floor float64
}

// newTermWeights derives IDFs from document frequencies over total documents; an unseen term counts as half a hit.
func newTermWeights(df []int, total int64) termWeights {
	w := termWeights{idf: make([]float64, len(df)), floor: fullQuery * math.Log(1+float64(total)/0.5)}
	for i, n := range df {
		w.idf[i] = math.Log(1 + float64(total)/max(float64(n), 0.5))
	}
	return w
}

// share counts the terms set in mask and the share of the query's weight they carry.
func (w termWeights) share(mask uint32) (int, float64) {
	n, got, sum := 0, 0.0, 0.0
	for i, v := range w.idf {
		sum += v
		if mask&(1<<i) != 0 {
			n++
			got += v
		}
	}
	if sum == 0 {
		return n, 0
	}
	return n, got / max(sum, w.floor)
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

// lexical scans each term once: per note its BM25 (name x3, description x2, body x1) and matched terms, plus the IDFs.
func (s *Store) lexical(ctx context.Context, terms []string) ([]lexRow, termWeights, error) {
	var q strings.Builder
	q.WriteString(`SELECT 0, count(*), 0.0, '' FROM docs WHERE kind <> 'record' UNION ALL
		SELECT d.kind = 'note', m.mask, m.score, d.path FROM (SELECT id, sum(bit) AS mask, sum(score) AS score FROM (`)
	args := make([]any, len(terms))
	for i, t := range terms {
		if i > 0 {
			q.WriteString(` UNION ALL `)
		}
		fmt.Fprintf(&q, `SELECT rowid AS id, %d AS bit, rank AS score FROM docs_fts
			WHERE docs_fts MATCH ? AND rank MATCH 'bm25(3.0, 2.0, 1.0)'`, 1<<i)
		args[i] = `"` + t + `"`
	}
	q.WriteString(`) GROUP BY id) m JOIN docs d ON d.id = m.id`)
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, termWeights{}, fmt.Errorf("bank: keyword recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []lexRow
	df := make([]int, len(terms))
	var note bool
	var mask, total int64
	var r lexRow
	for rows.Next() {
		if err := rows.Scan(&note, &mask, &r.bm25, &r.path); err != nil {
			return nil, termWeights{}, err
		}
		if r.path == "" {
			total = mask
			continue
		}
		for i := range df {
			df[i] += int(mask >> i & 1)
		}
		if note {
			r.bm25, r.mask = -r.bm25, uint32(mask)
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b lexRow) int { return cmp.Or(cmp.Compare(b.bm25, a.bm25), cmp.Compare(a.path, b.path)) })
	return out[:min(len(out), lexLimit)], newTermWeights(df, total), rows.Err()
}

// fillSnippets adds the matched excerpt to the keyword hits the budget can keep.
func (s *Store) fillSnippets(ctx context.Context, terms []string, hits []memo.RecallHit, req memo.RecallRequest) error {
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
		if h.LexScore > 0 {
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
	var p, snip string
	for rows.Next() {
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
		out = append(out, linkRow{})
		r := &out[len(out)-1]
		if err := rows.Scan(&r.doc, &r.kind, &r.target, &r.line); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// marks returns n comma-separated SQL placeholders.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// byScopes loads scope rows: notes tagged with a query term, or with no terms the repo's and project's; plus category.
func (s *Store) byScopes(ctx context.Context, req memo.RecallRequest, terms []string) ([]scopeRow, error) {
	var clauses []string
	var args []any
	add := func(kind string, vals ...string) {
		clauses = append(clauses, "(scope_kind = '"+kind+"' AND scope_val IN ("+marks(len(vals))+"))")
		for _, v := range vals {
			args = append(args, v)
		}
	}
	switch {
	case len(terms) > 0:
		add("keyword", terms...)
	default:
		if req.Repo != "" {
			add("repo", req.Repo)
		}
		if req.Project != "" {
			add("project", req.Project)
		}
	}
	if req.Category.IsValid() {
		add("category", string(req.Category))
	}
	if len(clauses) == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT doc, scope_kind, scope_val FROM doc_scopes WHERE `+
		strings.Join(clauses, " OR "), args...)
	if err != nil {
		return nil, fmt.Errorf("bank: scope recall: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []scopeRow
	var r scopeRow
	for rows.Next() {
		if err := rows.Scan(&r.doc, &r.kind, &r.val); err != nil {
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
	var p, name, desc, typ, cat, hash string
	var modNS, size int64
	var isStale, otherRepo, matchRepo, matchProj bool
	for rows.Next() {
		if err := rows.Scan(&p, &name, &desc, &typ, &cat, &hash, &modNS, &size, &isStale, &otherRepo, &matchRepo, &matchProj); err != nil {
			return 0, err
		}
		have := cands[p]
		have.hit.Name, have.hit.Description, have.hit.Hash, have.typ = name, desc, hash, memo.NoteType(typ)
		have.modNS, have.hit.Size, have.hit.Stale = modNS, size, isStale
		chosenCat, matchesExplicit := selectDocCategory(cat, req.Category, inferred)
		have.hit.Category = chosenCat
		have.seen = true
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
	for p, c := range cands {
		if !c.seen {
			delete(cands, p)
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
		return `SELECT d.path, d.name, d.description, d.type, ` + catExpr + `, d.hash, d.mod_ns, d.size,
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
	return `SELECT d.path, d.name, d.description, d.type, ` + catExpr + `, d.hash, d.mod_ns, d.size,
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

// fuse turns the recall signals into one weighted score per note and returns the hits best first.
func fuse(cands map[string]*candidate, w memo.RecallWeights, inferred []memo.FeedbackCategory) []memo.RecallHit {
	now := time.Now()
	all := make([]*candidate, 0, len(cands))
	top := 0.0
	for _, c := range cands {
		all = append(all, c)
		top = max(top, c.bm25)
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
	rank(func(a, b *candidate) bool { return a.graph > b.graph }, func(c *candidate) bool { return c.graph > 0 },
		func(c *candidate, v float64) { c.hit.GraphScore = w.Graph * v })
	rank(func(a, b *candidate) bool { return a.neighbor > b.neighbor }, func(c *candidate) bool { return c.neighbor > 0 },
		func(c *candidate, v float64) { c.hit.GraphScore += neighborShare * w.Graph * v })
	rank(func(a, b *candidate) bool { return a.scope > b.scope }, func(c *candidate) bool { return c.scope > 0 },
		func(c *candidate, v float64) { c.hit.ScopeScore = priorShare * w.Scope * v })
	rank(func(a, b *candidate) bool { return a.modNS > b.modNS }, func(*candidate) bool { return true },
		func(c *candidate, v float64) {
			c.hit.RecencyScore = priorShare * w.Recency * v * recencyDecay(c.modNS, now)
		})
	return scoreHits(all, top, w, inferred)
}

// scoreHits sums each note's evidence (keyword, semantic, cited code), then priors in proportion to that evidence.
func scoreHits(all []*candidate, top float64, w memo.RecallWeights, inferred []memo.FeedbackCategory) []memo.RecallHit {
	best := 0.0
	for _, c := range all {
		switch {
		case c.bm25 > 0:
			c.hit.LexScore = w.Lex * recallUnit * c.bm25 / top * c.hit.Coverage
		case c.hit.Terms > 0:
			c.hit.LexScore = w.Lex * recallUnit * keywordShare * c.hit.Coverage
		}
		c.hit.SemanticScore = w.Semantic * recallUnit * c.semRel
		best = max(best, evidence(c))
	}
	hits := make([]memo.RecallHit, 0, len(all))
	for _, c := range all {
		ev, share := evidence(c), 1.0
		if best > 0 {
			share = ev / best
		}
		c.hit.Neighbor = ev == 0 && c.neighbor > 0
		c.hit.ScopeScore *= share
		c.hit.RecencyScore *= share
		scale := typeScale(c.typ)
		if w.Scope > 0 {
			scale *= categoryScale(c.hit.Category, inferred)
		}
		c.hit.Score = (c.hit.LexScore + c.hit.SemanticScore + c.hit.GraphScore + c.hit.ScopeScore + c.hit.RecencyScore) * scale
		if c.hit.Score > 0 || best == 0 {
			hits = append(hits, c.hit)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	return hits
}

// evidence is the score a note earns by matching the request itself: its words, its meaning or the code it cites.
func evidence(c *candidate) float64 {
	ev := c.hit.LexScore + c.hit.SemanticScore
	if c.graph > 0 {
		ev += c.hit.GraphScore
	}
	return ev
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

// semanticHits ranks the active notes of repo (and unscoped ones) by cosine to the query, keeping the closest few.
func (s *Store) semanticHits(ctx context.Context, query, repo string) (semSignal, error) {
	q := s.sem.Embed(query)
	if q == nil {
		return semSignal{}, nil
	}
	snap, err := s.noteVectors(ctx)
	if err != nil {
		return semSignal{}, err
	}
	out := make([]semHit, 0, 2*semLimit)
	for i, p := range snap.paths {
		if repo != "" && len(snap.repos[i]) > 0 && !slices.Contains(snap.repos[i], repo) {
			continue
		}
		if cos := dot(q, snap.vec(i)); cos >= semFloor {
			out = append(out, semHit{path: p, cos: cos})
		}
	}
	slices.SortFunc(out, func(a, b semHit) int { return cmp.Or(cmp.Compare(b.cos, a.cos), cmp.Compare(a.path, b.path)) })
	return semSignal{top: out[:min(len(out), semLimit)], query: q, snap: snap}, nil
}

// cosine is the query's cosine to one note, or 0 when no embedding was made for either.
func (g semSignal) cosine(path string) float64 {
	if g.snap == nil {
		return 0
	}
	i, ok := g.snap.at[path]
	if !ok {
		return 0
	}
	return dot(g.query, g.snap.vec(i))
}

// dot is the inner product of two equal-length vectors, the cosine when both are unit length.
func dot(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var sum float32
	for i, v := range a {
		sum += v * b[i]
	}
	return float64(sum)
}

type semDocRow struct {
	path, hash, text string
	repos            []string
}

// semanticDocRows lists every active note's path, content hash, embedding text and repo scopes.
func (s *Store) semanticDocRows(ctx context.Context) ([]semDocRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.path, d.hash, d.name, d.description, COALESCE((SELECT
		group_concat(scope_val, char(10)) FROM doc_scopes WHERE doc = d.path AND scope_kind = 'repo'), '')
		FROM docs d WHERE d.kind = 'note' AND d.path NOT LIKE 'archive/%'`)
	if err != nil {
		return nil, fmt.Errorf("bank: semantic docs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []semDocRow
	var name, desc, repos string
	for rows.Next() {
		var r semDocRow
		if err := rows.Scan(&r.path, &r.hash, &name, &desc, &repos); err != nil {
			return nil, err
		}
		r.text = name + " " + desc
		if repos != "" {
			r.repos = strings.Split(repos, "\n")
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// fillSectionSpans points multi-topic notes at their best ## section and caps Coverage at it; oversize notes get 0.
func (s *Store) fillSectionSpans(hits []memo.RecallHit, terms []string, w termWeights) {
	if s.dir == "" || len(w.idf) == 0 {
		return
	}
	stems := make([]string, len(terms))
	for i, t := range terms {
		stems[i] = termStem(t)
	}
	for i := range hits {
		h := &hits[i]
		if h.Size <= 4096 && !strings.HasPrefix(h.Path, "feedback/") &&
			!strings.HasPrefix(h.Path, "reports/") && !strings.HasPrefix(h.Path, "principles/") {
			continue
		}
		if h.Size > maxPassageNote {
			h.Terms, h.Coverage = 0, 0
			continue
		}
		raw, err := os.ReadFile(s.abs(h.Path))
		if err != nil {
			continue
		}
		var mask uint32
		h.Section, h.StartLine, h.EndLine, mask = bestMarkdownSection(string(raw), h.Name+" "+h.Description, stems, w)
		if n, share := w.share(mask); share < h.Coverage {
			h.Terms, h.Coverage = n, share
		}
	}
}

// termStem trims a plural or verb ending so a substring test also finds the word's other forms.
func termStem(term string) string {
	for _, suffix := range []string{"ing", "ed", "es", "s"} {
		if stem, ok := strings.CutSuffix(term, suffix); ok && len(stem) >= 4 {
			return stem
		}
	}
	return term
}

// stemMask sets one bit per stem that lowercase text contains.
func stemMask(text string, stems []string) (mask uint32) {
	for i, stem := range stems {
		if strings.Contains(text, stem) {
			mask |= 1 << i
		}
	}
	return mask
}

// mdSection is one ## or ### section: its heading, 1-based line span, text from the heading on, and byte offset.
type mdSection struct {
	heading    string
	start, end int
	body       string
	off        int
}

// bestMarkdownSection finds the section that, with the note's head, holds the most query weight, and the terms there.
func bestMarkdownSection(raw, head string, stems []string, w termWeights) (string, int, int, uint32) {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	secs := splitMarkdownSections(text)
	low := strings.ToLower(text)
	lower := func(off, n int) string {
		if len(low) == len(text) {
			return low[off : off+n]
		}
		return strings.ToLower(text[off : off+n])
	}
	preamble := len(text)
	if len(secs) > 0 {
		preamble = secs[0].off
	}
	headMask := stemMask(strings.ToLower(head), stems)
	best, bestMask := -1, headMask|stemMask(lower(0, preamble), stems)
	_, bestShare := w.share(bestMask)
	for i, sec := range secs {
		mask := headMask | stemMask(lower(sec.off, len(sec.body)), stems)
		if _, share := w.share(mask); share > bestShare {
			best, bestMask, bestShare = i, mask, share
		}
	}
	if best < 0 {
		return "", 0, 0, bestMask
	}
	return secs[best].heading, secs[best].start, secs[best].end, bestMask
}

// splitMarkdownSections cuts text at ## and ### headings outside code fences; bodies are substrings, not copies.
func splitMarkdownSections(raw string) []mdSection {
	text := strings.ReplaceAll(raw, "\r\n", "\n")
	var secs []mdSection
	closeAt := func(off, line int) {
		if n := len(secs); n > 0 {
			secs[n-1].end, secs[n-1].body = line, text[secs[n-1].off:off]
		}
	}
	fenced, line := false, 0
	for off := 0; off <= len(text); line++ {
		n := strings.IndexByte(text[off:], '\n')
		if n < 0 {
			n = len(text) - off
		}
		l := text[off : off+n]
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fenced = !fenced
		}
		if !fenced && (strings.HasPrefix(l, "## ") || strings.HasPrefix(l, "### ")) {
			closeAt(off, line)
			secs = append(secs, mdSection{heading: strings.TrimSpace(strings.TrimLeft(l, "# ")), start: line + 1, off: off})
		}
		off += n + 1
	}
	closeAt(len(text), line)
	return secs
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
	var p, hash, name, desc, body string
	for rows.Next() {
		if err := rows.Scan(&p, &hash, &name, &desc, &body); err != nil {
			return nil, fmt.Errorf("bank: scan note text: %w", err)
		}
		out[p] = NoteText{Hash: hash, Text: strings.Join([]string{name, desc, body}, "\n")}
	}
	return out, rows.Err()
}
