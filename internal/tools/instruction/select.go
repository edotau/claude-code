package instruction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	sectionColumns  = `s.id,s.source,s.heading,s.title,s.body,s.paths,s.scope`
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
	// PreToolUse drops lexical-only hits and triggers ignore lexical rank, so skip FTS on path/trigger-only tool calls.
	if runLexical(req, paths) {
		if err := lexical(ctx, idx.db, req, len(paths) > 0, candidates); err != nil {
			return result, err
		}
	}
	if len(paths) > 0 || len(triggers) > 0 {
		if err := scoped(ctx, idx.db, paths, triggers, req.Exclude, candidates); err != nil {
			return result, err
		}
	}
	hits, capped := capPathOnly(idx.rank(req, paths, triggers, candidates))
	result = pack(hits, budget)
	result.Capped = capped
	return result, nil
}

func runLexical(req Request, paths []string) bool {
	if strings.TrimSpace(req.Text) == "" {
		return false
	}
	if req.For == ForPath || (req.For == ForCommand && len(paths) == 0) {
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

func lexical(ctx context.Context, db *sql.DB, req Request, needPaths bool, candidates map[SectionID]Hit) error {
	terms := lexicalTerms(req)
	if len(terms) == 0 {
		return nil
	}
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = `"` + term + `"`
	}
	query := `SELECT ` + sectionColumns + `, -bm25(instruction_fts,8.0,1.0)
		FROM instruction_fts JOIN instruction_sections s ON s.num=instruction_fts.rowid
		WHERE instruction_fts MATCH ?
		ORDER BY bm25(instruction_fts,8.0,1.0) LIMIT ?`
	rows, err := db.QueryContext(ctx, query, strings.Join(quoted, " OR "), lexicalRowLimit)
	if err != nil {
		return err
	}
	return collect(rows, candidates, true, needPaths)
}

func scoped(ctx context.Context, db *sql.DB, paths []string, triggers map[SectionID]int, exclude []SectionID, candidates map[SectionID]Hit) error {
	var clauses []string
	var args []any
	if len(paths) > 0 {
		sources, err := matchedSources(ctx, db, paths)
		if err != nil {
			return err
		}
		if len(sources) > 0 {
			marks := strings.TrimSuffix(strings.Repeat("?,", len(sources)), ",")
			clauses = append(clauses, `s.source IN (`+marks+`)`)
			for _, src := range sources {
				args = append(args, src)
			}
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
	return collect(rows, candidates, false, len(paths) > 0)
}

// matchedSources filters path-scoped files by glob before loading section bodies on PreToolUse.
func matchedSources(ctx context.Context, db *sql.DB, paths []string) (out []string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT source, paths FROM instruction_sections WHERE paths <> '[]'`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	seen := map[string]bool{}
	for rows.Next() {
		var src, raw string
		if err := rows.Scan(&src, &raw); err != nil {
			return nil, err
		}
		if seen[src] {
			continue
		}
		var globs []string
		if err := json.Unmarshal([]byte(raw), &globs); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(paths, func(p string) bool { return anyGlob(globs, p) }) {
			seen[src] = true
			out = append(out, src)
		}
	}
	slices.Sort(out)
	return out, rows.Err()
}

func collect(rows *sql.Rows, candidates map[SectionID]Hit, lexical, needPaths bool) (err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var hit Hit
		var paths string
		s := &hit.Section
		if err := rows.Scan(&s.ID, &s.Source, &s.Heading, &s.Title, &s.Body, &paths, &s.Scope, &hit.Score); err != nil {
			return err
		}
		if needPaths && paths != "" && paths != "[]" {
			if err := json.Unmarshal([]byte(paths), &s.Paths); err != nil {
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

func (idx *Index) rank(req Request, paths []string, triggers map[SectionID]int, candidates map[SectionID]Hit) []Hit {
	excluded := make(map[SectionID]bool, len(req.Exclude))
	for _, id := range req.Exclude {
		excluded[id] = true
	}
	var hits []Hit
	for _, hit := range candidates {
		s, keep := idx.policy(hit.Section)
		if !keep || excluded[s.ID] || !idx.inScope(s, req.Workdir) {
			continue
		}
		hit.Section = s
		hit = scoreHit(hit, paths, triggers[s.ID])
		if hit.Reason == "lexical" && hit.Score < req.Floor {
			continue // left out before packing, so it takes no room from a stronger match
		}
		if hit.Reason != "" {
			hits = append(hits, hit)
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Section.ID < hits[j].Section.ID
	})
	return hits
}

// capPathOnly keeps the first maxPathOnlyPerSource path-only hits of each source and names the ones it left out.
func capPathOnly(hits []Hit) (kept []Hit, capped []SectionID) {
	taken := map[SourcePath]int{}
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
	return kept, capped
}

// A manifest trigger and a path scope are the owner's explicit mappings, so each outranks any lexical score: bm25
// runs from about 1 to 60, and a bonus of 1 left a mapped section behind every loose word match.
const (
	pathBonus    = 100
	triggerBonus = 1000
)

// One path match must not pull a whole file: a glob over a source file otherwise admits every section of it.
const maxPathOnlyPerSource = 2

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
	if trigger > 0 { // the manifest's listed order alone ranks a triggered section: no path, word or priority gain moves it
		hit.Reason, hit.Score = "trigger", triggerBonus-float64(trigger)
		return hit
	}
	hit.Score *= float64(hit.Section.Priority) / 100
	return hit
}

func pathReason(reason string) string {
	if reason == "lexical" {
		return "path+lexical"
	}
	return "path"
}
