package instruction

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

// Prompt-term limits: candidates looked up, terms kept, and when a word is too common to tell sections apart.
const (
	maxTermCandidates = 40
	maxPromptTerms    = 12
	commonShare       = 2  // a word in more than 1/commonShare of the sections is dropped
	minCommonCorpus   = 20 // under this many sections no word is called common: a tiny index has no base rate
)

// stopwords are conversational words that match many sections without naming a topic.
var stopwords = func() map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsSeq("about after ahead again all also and any are back before can continue could did does done " +
		"earlier for from get give going good got had has have here how into its just like looks make more need next " +
		"not now one only our out please same should some thanks that the then there these they thing this those " +
		"too use want was what when where which will with would yes you your") {
		out[w] = true
	}
	return out
}()

// promptTerms is what one prompt is searched for: the FTS match text and, per kept word, the sections holding it.
type promptTerms struct {
	match    string
	sections []map[int64]bool // one set of section ids per kept prompt word, rarest word first
	total    int              // sections in the index
	roleOnly bool             // role topics are in the match: the coordination rule is not applied
}

// pickTerms builds the FTS query: the role's topics, then up to maxPromptTerms prompt words, rarest first.
func pickTerms(ctx context.Context, db *sql.DB, query, role string, topics map[string][]string) promptTerms {
	var pt promptTerms
	looked := 0
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM sections`).Scan(&pt.total)
	seen := map[string]bool{}
	var quoted []string
	for _, t := range textutil.Tokenize(strings.Join(topics[strings.ToLower(strings.TrimSpace(role))], " ")) {
		if !seen[t] {
			seen[t], pt.roleOnly = true, true
			quoted = append(quoted, quote(t))
		}
	}
	type cand struct {
		word string
		ids  map[int64]bool
	}
	var cands []cand
	for _, t := range textutil.Tokenize(query) {
		if len(t) < 3 || stopwords[t] || seen[t] || looked == maxTermCandidates {
			continue
		}
		seen[t] = true
		looked++
		if ids := matchIDs(ctx, db, t); len(ids) > 0 && (pt.total < minCommonCorpus || len(ids)*commonShare <= pt.total) {
			cands = append(cands, cand{t, ids})
		}
	}
	slices.SortStableFunc(cands, func(a, b cand) int { return cmp.Compare(len(a.ids), len(b.ids)) })
	for _, c := range cands[:min(len(cands), maxPromptTerms)] {
		quoted = append(quoted, quote(c.word))
		pt.sections = append(pt.sections, c.ids)
	}
	pt.match = strings.Join(quoted, " OR ")
	return pt
}

func quote(term string) string { return `"` + strings.ReplaceAll(term, `"`, ``) + `"` }

// matchIDs is the ids of the sections whose indexed text holds term; a query error is no match.
func matchIDs(ctx context.Context, db *sql.DB, term string) map[int64]bool {
	rows, err := db.QueryContext(ctx, `SELECT rowid FROM sections_fts WHERE sections_fts MATCH ?`, quote(term))
	if err != nil {
		return nil
	}
	defer rows.Close()
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids[id] = true
		}
	}
	return ids
}

// covers reports whether section id holds enough prompt words: two when the prompt kept three or more, else one.
func (pt promptTerms) covers(id int64) bool {
	if pt.roleOnly {
		return true
	}
	need, got := 1, 0
	if len(pt.sections) >= 3 {
		need = 2
	}
	for _, ids := range pt.sections {
		if ids[id] {
			got++
		}
	}
	return got >= need
}
