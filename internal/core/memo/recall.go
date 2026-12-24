package memo

import (
	"context"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/graph"
)

// RecallWeights tunes each recall signal; zero falls back to the default weight, negative disables it.
type RecallWeights struct {
	Lex      float64 `json:"lex,omitempty"`
	Graph    float64 `json:"graph,omitempty"`
	Scope    float64 `json:"scope,omitempty"`
	Semantic float64 `json:"semantic,omitempty"`
	Recency  float64 `json:"recency,omitempty"`
	Session  float64 `json:"session,omitempty"`
}

// Effective resolves defaults (0 -> default) and explicit signal disabling (<0 -> 0.0).
func (w RecallWeights) Effective() RecallWeights {
	resolve := func(v, def float64) float64 {
		if v < 0 {
			return 0
		}
		if v == 0 {
			return def
		}
		return v
	}
	return RecallWeights{
		Lex:      resolve(w.Lex, 1.0),
		Graph:    resolve(w.Graph, 1.0),
		Scope:    resolve(w.Scope, 0.5),
		Semantic: resolve(w.Semantic, 0.75),
		Recency:  resolve(w.Recency, 0.25),
		Session:  resolve(w.Session, 0.75),
	}
}

// RecallRequest specifies a lexical, graph-scoped, repo-scoped and session-scoped memory recall query.
type RecallRequest struct {
	Query         string           `json:"query,omitempty"`
	Repo          string           `json:"repo,omitempty"`
	Project       string           `json:"project,omitempty"`
	Category      FeedbackCategory `json:"category,omitempty"`
	SessionID     string           `json:"session_id,omitempty"`
	ActivePaths   []string         `json:"active_paths,omitempty"`
	ActiveSymbols []graph.NodeID   `json:"active_symbols,omitempty"`
	Keywords      []string         `json:"keywords,omitempty"`
	SemanticHits  []string         `json:"semantic_hits,omitempty"`
	Limit         int              `json:"limit,omitempty"`
	MaxBytes      int              `json:"max_bytes,omitempty"`
	MaxTokens     int              `json:"max_tokens,omitempty"`
	IncludeStale  bool             `json:"include_stale,omitempty"`
	NoSnippet     bool             `json:"no_snippet,omitempty"`
	Weights       RecallWeights    `json:"weights,omitzero"`
}

// RecallHit is one ranked memory note or entry returned by a recall query.
type RecallHit struct {
	DocID         DocID            `json:"doc_id"`
	Path          string           `json:"path"`
	Name          string           `json:"name"`
	Description   string           `json:"description,omitempty"`
	Category      FeedbackCategory `json:"category,omitempty"`
	Snippet       string           `json:"snippet,omitempty"`
	Score         float64          `json:"score"`
	LexScore      float64          `json:"lex_score,omitempty"`
	GraphScore    float64          `json:"graph_score,omitempty"`
	ScopeScore    float64          `json:"scope_score,omitempty"`
	SemanticScore float64          `json:"semantic_score,omitempty"`
	RecencyScore  float64          `json:"recency_score,omitempty"`
	SessionScore  float64          `json:"session_score,omitempty"`
	Terms         int              `json:"terms,omitempty"`
	Coverage      float64          `json:"coverage,omitempty"`
	Cosine        float64          `json:"cosine,omitempty"`
	Hash          string           `json:"hash,omitempty"`
	Neighbor      bool             `json:"neighbor,omitempty"`
	MatchedLinks  []LinkRef        `json:"matched_links,omitempty"`
	Section       string           `json:"section,omitempty"`
	StartLine     int              `json:"start_line,omitempty"`
	EndLine       int              `json:"end_line,omitempty"`
	Size          int64            `json:"size,omitempty"`
	Stale         bool             `json:"stale,omitempty"`
}

// GraphHit is one codegraph symbol or package match returned alongside memory notes when recall includes the graph.
type GraphHit struct {
	ID      graph.NodeID     `json:"id"`
	Kind    graph.NodeKind   `json:"kind"`
	Name    string           `json:"name"`
	File    string           `json:"file,omitempty"`
	Line    int              `json:"line,omitempty"`
	SymKind graph.SymbolKind `json:"sym_kind,omitempty"`
	Sig     string           `json:"sig,omitempty"`
}

// RecallResult holds the ranked hits and budget metadata for a RecallRequest.
type RecallResult struct {
	Request         RecallRequest `json:"request"`
	Hits            []RecallHit   `json:"hits,omitempty"`
	Graph           []GraphHit    `json:"graph,omitempty"`
	TotalBytes      int           `json:"total_bytes"`
	EstimatedTokens int           `json:"estimated_tokens,omitempty"`
	Truncated       bool          `json:"truncated,omitempty"`
	Notes           []string      `json:"notes,omitempty"`
}

// NoteLookup resolves codegraph node ids to linked memory notes (used by graph impact --with-notes).
type NoteLookup interface {
	NotesFor(ctx context.Context, nodes []graph.NodeID) ([]IndexRow, error)
}

// Store is the read-only recall and stale-check contract; CheckStale never mutates database state.
type Store interface {
	NoteLookup
	Recall(ctx context.Context, req RecallRequest) (RecallResult, error)
	CheckStale(ctx context.Context, resolver graph.Resolver, root string) ([]StaleLink, error)
}

// StaleMarker is optionally implemented by read-write stores to persist staleness flags to disk.
type StaleMarker interface {
	MarkStale(ctx context.Context, resolver graph.Resolver, root string) ([]StaleLink, error)
}

// WorkingStore extends Store with session-scoped memory; Remember rejects an empty sessionID.
type WorkingStore interface {
	Store
	Remember(ctx context.Context, sessionID string, entry Entry) error
	ClearSession(ctx context.Context, sessionID string) error
}

// SessionForker extends WorkingStore with copy-on-write child sessions that CommitSession merges into the parent.
type SessionForker interface {
	WorkingStore
	ForkSession(parentID, childID string) error
	CommitSession(ctx context.Context, childID, parentID string) error
}

// Recall gate: keywords alone need strongCoverage of the query's term weight, meaning alone needs strongCosine.
const (
	strongCoverage = 0.75
	strongCosine   = 0.5
)

// Relevant keeps a hit citing the active code, or matching by words and meaning together; with no embedding, two words.
func (h RecallHit) Relevant(words []string) bool {
	for _, l := range h.MatchedLinks {
		if l.Kind.IsCode() && !h.Neighbor {
			return true
		}
	}
	if h.Cosine == 0 {
		return h.Terms >= max(1, min(2, len(words)))
	}
	return h.Coverage/strongCoverage+max(h.Cosine, 0)/strongCosine >= 1
}

// RecallCasesSchema versions the recall eval case file and its report.
const RecallCasesSchema = 1

// RecallCase is one eval prompt and the notes any of which should come first; with none, nothing should be recalled.
type RecallCase struct {
	Prompt string   `json:"prompt"`
	Want   []string `json:"want,omitempty"`
}

// RecallFloor is the lowest counts an eval may score before it is reported as regressed; zero sets no floor.
type RecallFloor struct {
	First int `json:"first,omitempty"`
	Top5  int `json:"top5,omitempty"`
	Quiet int `json:"quiet,omitempty"`
}

// RecallCases is the eval case file a bank keeps at eval/recall.json.
type RecallCases struct {
	Schema int          `json:"schema"`
	Floor  RecallFloor  `json:"floor,omitzero"`
	Cases  []RecallCase `json:"cases"`
}

// RecallCaseResult is what one case recalled: the notes in order, the wanted note's place (0 if absent) and the cost.
type RecallCaseResult struct {
	Prompt string   `json:"prompt"`
	Want   []string `json:"want,omitempty"`
	Got    []string `json:"got,omitempty"`
	Place  int      `json:"place,omitempty"`
	Pass   bool     `json:"pass"`
	Bytes  int      `json:"bytes"`
	Micros int64    `json:"micros"`
}

// RecallEval scores an eval: First, Top5 and MRR over cases that want a note, Quiet over cases that want none.
type RecallEval struct {
	Schema       int                `json:"schema"`
	Wanted       int                `json:"wanted"`
	First        int                `json:"first"`
	Top5         int                `json:"top5"`
	MRR          float64            `json:"mrr"`
	Unwanted     int                `json:"unwanted"`
	Quiet        int                `json:"quiet"`
	Bytes        int                `json:"bytes"`
	Lines        int                `json:"lines"`
	MedianMicros int64              `json:"median_micros"`
	Floor        RecallFloor        `json:"floor,omitzero"`
	Regressed    []string           `json:"regressed,omitempty"`
	Results      []RecallCaseResult `json:"results"`
}

// Add scores one case from the notes recalled for it, in order, the bytes injected and the time taken.
func (e *RecallEval) Add(c RecallCase, got []string, bytes int, micros int64) {
	res := RecallCaseResult{Prompt: c.Prompt, Want: c.Want, Got: got, Bytes: bytes, Micros: micros}
	e.Bytes += bytes
	e.Lines += len(got)
	if len(c.Want) == 0 {
		e.Unwanted++
		if res.Pass = len(got) == 0; res.Pass {
			e.Quiet++
		}
		e.Results = append(e.Results, res)
		return
	}
	e.Wanted++
	res.Place = 1 + slices.IndexFunc(got, func(p string) bool { return slices.Contains(c.Want, p) })
	if res.Pass = res.Place == 1; res.Pass {
		e.First++
	}
	if res.Place >= 1 && res.Place <= 5 {
		e.Top5++
	}
	if res.Place > 0 {
		e.MRR += 1 / float64(res.Place)
	}
	e.Results = append(e.Results, res)
}

// Close averages MRR, takes the median time and lists each count that fell under floor.
func (e *RecallEval) Close(floor RecallFloor) {
	e.Schema, e.Floor = RecallCasesSchema, floor
	if e.Wanted > 0 {
		e.MRR /= float64(e.Wanted)
	}
	if n := len(e.Results); n > 0 {
		times := make([]int64, n)
		for i, r := range e.Results {
			times[i] = r.Micros
		}
		slices.Sort(times)
		e.MedianMicros = times[n/2]
	}
	for _, f := range []struct {
		name      string
		got, want int
	}{{"first", e.First, floor.First}, {"top5", e.Top5, floor.Top5}, {"quiet", e.Quiet, floor.Quiet}} {
		if f.got < f.want {
			e.Regressed = append(e.Regressed, fmt.Sprintf("%s %d < %d", f.name, f.got, f.want))
		}
	}
}
