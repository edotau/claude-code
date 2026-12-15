package instruction

import (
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
	result := Result{Budget: budget}
	if !idx.manifest.Enabled || budget.Bytes == 0 {
		return result, nil
	}
	paths, triggers, err := idx.requestScope(req)
	if err != nil {
		return result, err
	}
	candidates := map[SectionID]Hit{}
	var catalog []sourceGlobs
	var decodedPaths map[string][]string
	if len(paths) > 0 {
		catalog, decodedPaths, err = idx.loadPathCatalog(ctx)
		if err != nil {
			return result, err
		}
	}
	var db querier = idx.db
	if terms := lexicalTerms(req); runLexical(req) && len(terms) > 0 {
		tx, done, err := idx.snapshot(ctx)
		if err != nil {
			return result, err
		}
		defer done()
		db = tx
		if err := lexical(ctx, db, terms, len(paths) > 0, decodedPaths, candidates); err != nil {
			return result, err
		}
	}
	if len(paths) > 0 || len(triggers) > 0 {
		if err := idx.scoped(ctx, db, matchedSources(idx.pathCatalog(catalog), paths), triggers, req.Exclude, decodedPaths, candidates); err != nil {
			return result, err
		}
	}
	hits, capped := capPathOnly(idx.rank(req, paths, triggers, candidates))
	result, err = packLazy(ctx, db, hits, budget)
	if err != nil {
		return result, err
	}
	for i := range result.Hits {
		result.Hits[i].Section.Paths = slices.Clone(result.Hits[i].Section.Paths)
	}
	result.Capped = capped
	return result, nil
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

func lexical(ctx context.Context, db querier, terms []string, needPaths bool, decoded map[string][]string, candidates map[SectionID]Hit) error {
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = `"` + term + `"`
	}
	query := `SELECT ` + headColumns + `, -bm25(instruction_fts,8.0,1.0)
		FROM instruction_fts JOIN instruction_sections s ON s.num=instruction_fts.rowid
		WHERE instruction_fts MATCH ?
		ORDER BY bm25(instruction_fts,8.0,1.0) LIMIT ?`
	rows, err := db.QueryContext(ctx, query, strings.Join(quoted, " OR "), lexicalRowLimit)
	if err != nil {
		return err
	}
	return collectWithPaths(rows, candidates, true, needPaths, false, decoded)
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

// loadPathCatalog reads and caches decoded path globs for all path-scoped sources in this index.
func (idx *Index) loadPathCatalog(ctx context.Context) (sources []sourceGlobs, decoded map[string][]string, err error) {
	cached, st, ok := lookupDBState(idx.dbPath)
	if cached != nil && cached.pathsLoaded {
		return cached.pathSources, cached.decodedJSON, nil
	}
	rows, err := idx.db.QueryContext(ctx, `SELECT DISTINCT source, paths FROM instruction_sections`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	decoded = map[string][]string{}
	for rows.Next() {
		var src, raw string
		if err := rows.Scan(&src, &raw); err != nil {
			return nil, nil, err
		}
		globs, seenRaw := decoded[raw]
		if !seenRaw {
			if err := json.Unmarshal([]byte(raw), &globs); err != nil {
				return nil, nil, err
			}
			decoded[raw] = globs
		}
		sources = append(sources, sourceGlobs{source: src, globs: globs})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if ok {
		root, realRoot := idx.root, idx.realRoot
		if cached != nil && cached.root != "" {
			root, realRoot = cached.root, cached.realRoot
		}
		storeDBState(idx.dbPath, &cachedDBState{
			stamp: st, root: root, realRoot: realRoot,
			pathsLoaded: true, pathSources: sources, decodedJSON: decoded,
		})
	}
	return sources, decoded, nil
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
	excluded := make(map[SectionID]bool, len(req.Exclude))
	for _, id := range req.Exclude {
		excluded[id] = true
	}
	harnessChecked, harnessOK := false, true
	var hits []Hit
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
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(string(a.Section.ID), string(b.Section.ID))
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
