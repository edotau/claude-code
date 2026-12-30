package instruction

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textx"
)

// inlineBodyBytes is an eighth of a 4 KiB page: shorter bodies ride in the head query, longer ones load if they fit.
const inlineBodyBytes = "512"

const (
	sectionColumns  = `s.id,s.source,s.heading,s.title,s.body,s.paths,s.scope`
	headColumns     = `s.id,s.source,s.heading,s.title,s.paths,s.scope,CASE WHEN octet_length(s.body)<=` + inlineBodyBytes + ` THEN s.body END`
	maxLexicalTerms = 16
	lexicalRowLimit = 40
)

func (idx *Index) Select(ctx context.Context, req Request) (Result, error) {
	budget, err := idx.budget(req)
	if err != nil {
		return Result{}, err
	}
	if !idx.manifest.Enabled || budget.Bytes == 0 {
		return Result{Budget: budget}, nil
	}
	paths, triggers, err := idx.requestScope(req)
	if err != nil {
		return Result{Budget: budget}, err
	}
	terms := lexicalTerms(req)
	doLexical := runLexical(req) && len(terms) > 0
	if !doLexical && len(paths) == 0 && len(triggers) == 0 {
		return Result{Budget: budget, Hits: []Hit{}}, nil
	}
	return idx.selectCandidates(ctx, req, budget, paths, triggers, terms, doLexical)
}

func (idx *Index) selectCandidates(
	ctx context.Context, req Request, budget Budget, paths []string, triggers map[SectionID]int, terms []string, doLexical bool,
) (Result, error) {
	var cached *cachedDBState
	var st dbStateStamp
	var cacheOK bool
	if len(paths) > 0 || len(triggers) > 0 {
		cached, st, cacheOK = lookupDBState(idx.dbPath)
	}
	var catalog []sourceGlobs
	var decodedPaths map[string][]string
	var err error
	if len(paths) > 0 {
		catalog, decodedPaths, cached, err = idx.loadPathCatalogCached(ctx, cached, st, cacheOK)
		if err != nil {
			return Result{Budget: budget}, err
		}
	}
	db, done, err := idx.selectDB(ctx, doLexical, len(paths) > 0 || len(triggers) > 0)
	if err != nil {
		return Result{Budget: budget}, err
	}
	defer done()
	if !doLexical && cacheOK && db == idx.db {
		if hits, ok := idx.rankCachedScoped(cached, req, catalog, paths, triggers); ok {
			return idx.finishHits(ctx, db, hits, budget)
		}
	}
	candidates := map[SectionID]Hit{}
	if doLexical {
		if err := idx.runLexicalQuery(ctx, db, terms, len(paths) > 0, decodedPaths, candidates); err != nil {
			return Result{Budget: budget}, err
		}
	}
	if len(paths) > 0 || len(triggers) > 0 {
		var sources []string
		if len(paths) > 0 {
			sources = matchedSources(idx.pathCatalog(catalog), paths)
		}
		if err := idx.scopedCached(ctx, db, cached, st, cacheOK, sources, triggers, req.Exclude, decodedPaths, candidates); err != nil {
			return Result{Budget: budget}, err
		}
	}
	return idx.finishHits(ctx, db, idx.rank(req, paths, triggers, candidates), budget)
}

func (idx *Index) finishHits(ctx context.Context, db querier, ranked []Hit, budget Budget) (Result, error) {
	kept, capped := capPathOnly(ranked)
	result, err := packLazy(ctx, db, kept, budget)
	if err != nil {
		return result, err
	}
	cloneHitPaths(result.Hits)
	result.Capped = capped
	return result, nil
}

func cloneHitPaths(hits []Hit) {
	for i := range hits {
		if len(hits[i].Section.Paths) > 0 {
			hits[i].Section.Paths = slices.Clone(hits[i].Section.Paths)
		}
	}
}

func (idx *Index) rankCachedScoped(
	cached *cachedDBState, req Request, catalog []sourceGlobs, paths []string, triggers map[SectionID]int,
) ([]Hit, bool) {
	var sources []string
	if len(paths) > 0 {
		sources = matchedSources(idx.pathCatalog(catalog), paths)
	}
	if len(sources) == 0 && len(triggers) == 0 {
		return nil, true
	}
	total, ok := cachedScopedCount(cached, sources, triggers)
	if !ok {
		return nil, false
	}
	hits := collectCachedScoped(cached, sources, triggers, total)
	return idx.rankSlice(req, paths, triggers, hits), true
}

func cachedScopedCount(cached *cachedDBState, sources []string, triggers map[SectionID]int) (int, bool) {
	total := len(triggers)
	for _, src := range sources {
		secs, ok := cached.sourceSections(src)
		if !ok {
			return 0, false
		}
		total += len(secs)
	}
	for id := range triggers {
		if _, ok := cached.sectionByID(id); !ok {
			return 0, false
		}
	}
	return total, true
}

func collectCachedScoped(cached *cachedDBState, sources []string, triggers map[SectionID]int, total int) []Hit {
	hits := make([]Hit, 0, total)
	var seen map[SectionID]struct{}
	if len(triggers) > 0 {
		seen = make(map[SectionID]struct{}, len(triggers))
		for id := range triggers {
			if sec, ok := cached.sectionByID(id); ok {
				seen[id] = struct{}{}
				hits = append(hits, Hit{Section: sec})
			}
		}
	}
	for _, src := range sources {
		secs, _ := cached.sourceSections(src)
		for _, sec := range secs {
			if seen != nil {
				if _, dup := seen[sec.ID]; dup {
					continue
				}
			}
			hits = append(hits, Hit{Section: sec})
		}
	}
	return hits
}

func (idx *Index) rankSlice(req Request, paths []string, triggers map[SectionID]int, in []Hit) []Hit {
	var excluded map[SectionID]bool
	if len(req.Exclude) > 0 {
		excluded = make(map[SectionID]bool, len(req.Exclude))
		for _, id := range req.Exclude {
			excluded[id] = true
		}
	}
	harnessChecked, harnessOK := false, true
	out := in[:0]
	for _, hit := range in {
		s, keep := idx.policy(hit.Section)
		if !keep || excluded[s.ID] {
			continue
		}
		if s.Scope == "harness" && req.Workdir != "" {
			if !harnessChecked {
				harnessOK = idx.workdirInHarness(req.Workdir)
				harnessChecked = true
			}
			if !harnessOK {
				continue
			}
		}
		hit.Section = s
		hit = scoreHit(hit, paths, triggers[s.ID])
		if hit.Reason == "lexical" && (hit.Score < req.Floor || (req.RulesOnly && !ruleSource(s.Source))) {
			continue
		}
		if hit.Reason != "" {
			out = append(out, hit)
		}
	}
	clear(in[len(out):])
	slices.SortFunc(out, func(a, b Hit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), strings.Compare(string(a.Section.ID), string(b.Section.ID)))
	})
	return out
}

func (idx *Index) selectDB(ctx context.Context, doLexical, doScoped bool) (querier, func(), error) {
	if !doLexical || !doScoped {
		return idx.db, func() {}, nil
	}
	return idx.snapshot(ctx)
}

// querier is the read side Select needs: the database, or one snapshot of it.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// snapshot opens a read transaction that takes no write lock, so a rebuild cannot change rows between the two reads.
func (idx *Index) snapshot(ctx context.Context) (querier, func(), error) {
	conn, err := idx.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	done := func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		_ = conn.Close()
	}
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		done()
		return nil, nil, err
	}
	return conn, done, nil
}

// runLexical reports whether FTS runs; path and command tool calls skip it since their lexical-only hits are dropped.
func runLexical(req Request) bool {
	if strings.TrimSpace(req.Text) == "" {
		return false
	}
	if req.For == ForPath || req.For == ForCommand {
		return false
	}
	return true
}

func lexicalTerms(req Request) []string {
	if req.For == ForSearch {
		terms := textx.Tokenize(req.Text)
		slices.Sort(terms)
		return slices.Compact(terms)
	}
	return textx.Keywords(req.Text, maxLexicalTerms)
}

const lexicalSQL = `SELECT ` + headColumns + `, -bm25(instruction_fts,8.0,1.0)
		FROM instruction_fts JOIN instruction_sections s ON s.num=instruction_fts.rowid
		WHERE instruction_fts MATCH ?
		ORDER BY bm25(instruction_fts,8.0,1.0) LIMIT ?`

func (idx *Index) runLexicalQuery(
	ctx context.Context, db querier, terms []string, needPaths bool, decoded map[string][]string, candidates map[SectionID]Hit,
) error {
	var expr strings.Builder
	for i, term := range terms {
		if i > 0 {
			expr.WriteString(" OR ")
		}
		expr.WriteByte('"')
		expr.WriteString(term)
		expr.WriteByte('"')
	}
	var (
		rows *sql.Rows
		err  error
	)
	if db == idx.db {
		stmt, perr := idx.prepareLexical(ctx)
		if perr != nil {
			return perr
		}
		rows, err = stmt.QueryContext(ctx, expr.String(), lexicalRowLimit)
	} else {
		rows, err = db.QueryContext(ctx, lexicalSQL, expr.String(), lexicalRowLimit)
	}
	if err != nil {
		return err
	}
	return collectWithPaths(rows, candidates, true, needPaths, false, decoded)
}

func (idx *Index) prepareLexical(ctx context.Context) (*sql.Stmt, error) {
	idx.lexicalMu.Lock()
	defer idx.lexicalMu.Unlock()
	if idx.lexicalStmt != nil {
		return idx.lexicalStmt, nil
	}
	stmt, err := idx.db.PrepareContext(ctx, lexicalSQL)
	if err != nil {
		return nil, err
	}
	idx.lexicalStmt = stmt
	return stmt, nil
}

func (idx *Index) scopedCached(
	ctx context.Context, db querier, cached *cachedDBState, st dbStateStamp, cacheOK bool,
	sources []string, triggers map[SectionID]int, exclude []SectionID,
	decoded map[string][]string, candidates map[SectionID]Hit,
) error {
	if len(sources) == 0 && len(triggers) == 0 {
		return nil
	}
	if !cacheOK || db != idx.db {
		return idx.scoped(ctx, db, sources, triggers, exclude, decoded, candidates)
	}
	var missSources []string
	var missIDs []SectionID
	var excl map[SectionID]bool
	if len(exclude) > 0 {
		excl = make(map[SectionID]bool, len(exclude))
		for _, id := range exclude {
			excl[id] = true
		}
	}
	for _, src := range sources {
		if secs, ok := cached.sourceSections(src); ok {
			addCachedSections(secs, excl, candidates)
		} else {
			missSources = append(missSources, src)
		}
	}
	for id := range triggers {
		if sec, ok := cached.sectionByID(id); ok {
			if !excl[sec.ID] {
				if _, exists := candidates[sec.ID]; !exists {
					candidates[sec.ID] = Hit{Section: sec}
				}
			}
		} else {
			missIDs = append(missIDs, id)
		}
	}
	if len(missSources) == 0 && len(missIDs) == 0 {
		return nil
	}
	if cached == nil {
		cached = &cachedDBState{stamp: st, root: idx.root, realRoot: idx.realRoot}
		storeDBState(idx.dbPath, cached)
	}
	return idx.fillScopedCache(ctx, db, cached, missSources, missIDs, excl, decoded, candidates)
}

func addCachedSections(secs []Section, excl map[SectionID]bool, candidates map[SectionID]Hit) {
	for _, sec := range secs {
		if excl[sec.ID] {
			continue
		}
		if _, exists := candidates[sec.ID]; !exists {
			candidates[sec.ID] = Hit{Section: sec}
		}
	}
}

func (idx *Index) fillScopedCache(
	ctx context.Context, db querier, cached *cachedDBState,
	missSources []string, missIDs []SectionID, excl map[SectionID]bool,
	decoded map[string][]string, candidates map[SectionID]Hit,
) error {
	loaded := map[SectionID]Hit{}
	missTrig := make(map[SectionID]int, len(missIDs))
	for _, id := range missIDs {
		missTrig[id] = 1
	}
	if err := idx.scoped(ctx, db, missSources, missTrig, nil, decoded, loaded); err != nil {
		return err
	}
	bySrc := make(map[string][]Section, len(missSources))
	byID := make(map[SectionID]Section, len(loaded))
	for _, hit := range loaded {
		sec := hit.Section
		byID[sec.ID] = sec
		if len(missSources) > 0 {
			bySrc[string(sec.Source)] = append(bySrc[string(sec.Source)], sec)
		}
		if !excl[sec.ID] {
			if _, exists := candidates[sec.ID]; !exists {
				candidates[sec.ID] = hit
			}
		}
	}
	cached.storeSections(missSources, bySrc, missIDs, byID)
	return nil
}

func (idx *Index) scoped(
	ctx context.Context, db querier, sources []string, triggers map[SectionID]int, exclude []SectionID,
	decoded map[string][]string, candidates map[SectionID]Hit,
) error {
	var clauses []string
	var args []any
	if len(sources) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(sources)), ",")
		clauses = append(clauses, `s.source IN (`+marks+`)`)
		for _, src := range sources {
			args = append(args, src)
		}
	}
	if len(triggers) > 0 {
		ids := make([]SectionID, 0, len(triggers))
		for id := range triggers {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		clauses = append(clauses, `s.id IN (`+marks+`)`)
		for _, id := range ids {
			args = append(args, string(id))
		}
	}
	if len(clauses) == 0 {
		return nil
	}
	where := "(" + strings.Join(clauses, " OR ") + ")"
	if len(exclude) > 0 && len(exclude) <= 128 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(exclude)), ",")
		where += ` AND s.id NOT IN (` + marks + `)`
		for _, id := range exclude {
			args = append(args, string(id))
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT `+sectionColumns+`, 0.0 FROM instruction_sections s WHERE `+where, args...)
	if err != nil {
		return err
	}
	return collectWithPaths(rows, candidates, false, decoded != nil, true, decoded)
}

func (idx *Index) loadPathCatalogCached(
	ctx context.Context, cached *cachedDBState, st dbStateStamp, ok bool,
) (sources []sourceGlobs, decoded map[string][]string, entry *cachedDBState, err error) {
	if cached != nil && cached.pathsLoaded {
		return cached.pathSources, cached.decodedJSON, cached, nil
	}
	rows, err := idx.db.QueryContext(ctx, `SELECT DISTINCT source, paths FROM instruction_sections`)
	if err != nil {
		return nil, nil, cached, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	decoded = map[string][]string{}
	for rows.Next() {
		var src, raw string
		if err := rows.Scan(&src, &raw); err != nil {
			return nil, nil, cached, err
		}
		globs, seenRaw := decoded[raw]
		if !seenRaw {
			if err := json.Unmarshal([]byte(raw), &globs); err != nil {
				return nil, nil, cached, err
			}
			decoded[raw] = globs
		}
		sources = append(sources, sourceGlobs{source: src, globs: globs})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, cached, err
	}
	if ok {
		root, realRoot := idx.root, idx.realRoot
		if cached != nil && cached.root != "" {
			root, realRoot = cached.root, cached.realRoot
		}
		next := &cachedDBState{
			stamp: st, root: root, realRoot: realRoot,
			pathsLoaded: true, pathSources: sources, decodedJSON: decoded,
		}
		storeDBState(idx.dbPath, next)
		cached = next
	}
	return sources, decoded, cached, nil
}

// pathCatalog puts a manifest override's paths in place of the file's frontmatter globs and drops unscoped files.
func (idx *Index) pathCatalog(indexed []sourceGlobs) []sourceGlobs {
	out := make([]sourceGlobs, 0, len(indexed))
	for _, entry := range indexed {
		if o, ok := idx.manifest.Overrides[SourcePath(entry.source)]; ok && o.Paths != nil {
			entry.globs = o.Paths
		}
		if len(entry.globs) > 0 {
			out = append(out, entry)
		}
	}
	return out
}

// matchedSources filters path-scoped files by glob before loading section bodies on PreToolUse.
func matchedSources(catalog []sourceGlobs, paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, entry := range catalog {
		if seen[entry.source] {
			continue
		}
		if slices.ContainsFunc(paths, func(p string) bool { return anyGlob(entry.globs, p) }) {
			seen[entry.source] = true
			out = append(out, entry.source)
		}
	}
	slices.Sort(out)
	return out
}

func collect(rows *sql.Rows, candidates map[SectionID]Hit, lexical, needPaths bool) error {
	return collectWithPaths(rows, candidates, lexical, needPaths, true, nil)
}

func collectWithPaths(
	rows *sql.Rows, candidates map[SectionID]Hit, lexical, needPaths, withBody bool, decoded map[string][]string,
) (err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()
	var hit Hit
	var paths string
	var inline sql.NullString
	s := &hit.Section
	for rows.Next() {
		hit = Hit{}
		if err := scanSection(rows, &hit, &paths, &inline, withBody); err != nil {
			return err
		}
		if needPaths && paths != "" && paths != "[]" {
			if globs, ok := decoded[paths]; ok {
				s.Paths = globs
			} else if err := json.Unmarshal([]byte(paths), &s.Paths); err != nil {
				return err
			}
		}
		if lexical {
			hit.Reason = "lexical"
		}
		if _, exists := candidates[s.ID]; !exists {
			candidates[s.ID] = hit
		}
	}
	return rows.Err()
}

// scanSection reads one row; with withBody false the body column is absent and packLazy loads it later.
func scanSection(rows *sql.Rows, hit *Hit, paths *string, inline *sql.NullString, withBody bool) error {
	s := &hit.Section
	if withBody {
		return rows.Scan(&s.ID, &s.Source, &s.Heading, &s.Title, &s.Body, paths, &s.Scope, &hit.Score)
	}
	if err := rows.Scan(&s.ID, &s.Source, &s.Heading, &s.Title, paths, &s.Scope, inline, &hit.Score); err != nil {
		return err
	}
	s.Body, hit.long = inline.String, !inline.Valid
	return nil
}

func (idx *Index) rank(req Request, paths []string, triggers map[SectionID]int, candidates map[SectionID]Hit) []Hit {
	var excluded map[SectionID]bool
	if len(req.Exclude) > 0 {
		excluded = make(map[SectionID]bool, len(req.Exclude))
		for _, id := range req.Exclude {
			excluded[id] = true
		}
	}
	harnessChecked, harnessOK := false, true
	hits := make([]Hit, 0, len(candidates))
	for _, hit := range candidates {
		s, keep := idx.policy(hit.Section)
		if !keep || excluded[s.ID] {
			continue
		}
		if s.Scope == "harness" && req.Workdir != "" {
			if !harnessChecked {
				harnessOK = idx.workdirInHarness(req.Workdir)
				harnessChecked = true
			}
			if !harnessOK {
				continue
			}
		}
		hit.Section = s
		hit = scoreHit(hit, paths, triggers[s.ID])
		if hit.Reason == "lexical" && (hit.Score < req.Floor || (req.RulesOnly && !ruleSource(s.Source))) {
			continue
		}
		if hit.Reason != "" {
			hits = append(hits, hit)
		}
	}
	slices.SortFunc(hits, func(a, b Hit) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), strings.Compare(string(a.Section.ID), string(b.Section.ID)))
	})
	return hits
}

// ruleSource reports a file under a rules directory, the one corpus a RulesOnly word match may recall.
func ruleSource(src SourcePath) bool {
	return strings.HasPrefix(string(src), "rules/") || strings.Contains(string(src), "/rules/")
}

// capPathOnly keeps the first maxPathOnlyPerSource path-only hits of each source and names the ones it left out.
func capPathOnly(hits []Hit) (kept []Hit, capped []SectionID) {
	taken := map[SourcePath]int{}
	kept = hits[:0]
	for _, hit := range hits {
		if hit.Reason == "path" || hit.Reason == "path+lexical" {
			if taken[hit.Section.Source] >= maxPathOnlyPerSource {
				capped = append(capped, hit.Section.ID)
				continue
			}
			taken[hit.Section.Source]++
		}
		kept = append(kept, hit)
	}
	clear(hits[len(kept):])
	return kept, capped
}

// pathBonus and triggerBonus lift owner-mapped sections above bm25 scores, which run from about 1 to 60.
const (
	pathBonus    = 100
	triggerBonus = 1000
)

// One path match must not pull a whole file: a glob over a source file otherwise admits every section of it.
const maxPathOnlyPerSource = 2

// scoreHit scores one hit; a manifest trigger ranks by its listed order alone, ignoring path, word and priority.
func scoreHit(hit Hit, paths []string, trigger int) Hit {
	if hit.Section.Tier == TierPathOnly {
		hit.Reason, hit.Score = "", 0
	}
	if hit.Section.Tier != TierRecall {
		for _, p := range paths {
			if anyGlob(hit.Section.Paths, p) {
				hit.Reason = pathReason(hit.Reason)
				hit.Score += pathBonus
				break
			}
		}
	}
	if trigger > 0 {
		hit.Reason, hit.Score = "trigger", triggerBonus-float64(trigger)
		return hit
	}
	hit.Score *= float64(hit.Section.Priority) / 100
	return hit
}

// pathReason adds the path marker to a hit's reason.
func pathReason(reason string) string {
	if reason == "lexical" {
		return "path+lexical"
	}
	return "path"
}
