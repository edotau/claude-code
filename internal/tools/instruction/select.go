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
		if err := lexical(ctx, idx.db, req, candidates); err != nil {
			return result, err
		}
	}
	if len(paths) > 0 || len(triggers) > 0 {
		if err := scoped(ctx, idx.db, paths, triggers, candidates); err != nil {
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

func lexical(ctx context.Context, db *sql.DB, req Request, candidates map[SectionID]Hit) error {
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
		WHERE instruction_fts MATCH ?`
	rows, err := db.QueryContext(ctx, query, strings.Join(quoted, " OR "))
	if err != nil {
		return err
	}
	return collect(rows, candidates, true)
}

func scoped(ctx context.Context, db *sql.DB, paths []string, triggers map[SectionID]int, candidates map[SectionID]Hit) error {
	var clauses []string
	var args []any
	if len(paths) > 0 {
		clauses = append(clauses, `s.paths <> '[]'`)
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
	rows, err := db.QueryContext(ctx, `SELECT `+sectionColumns+`, 0.0 FROM instruction_sections s WHERE `+strings.Join(clauses, " OR "), args...)
	if err != nil {
		return err
	}
	return collect(rows, candidates, false)
}

func collect(rows *sql.Rows, candidates map[SectionID]Hit, lexical bool) (err error) {
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var hit Hit
		var paths string
		s := &hit.Section
		if err := rows.Scan(&s.ID, &s.Source, &s.Heading, &s.Title, &s.Body, &paths, &s.Scope, &hit.Score); err != nil {
			return err
		}
		if paths != "" && paths != "[]" {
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
