package memo

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

// RecallWeights tunes the relative contribution of each recall signal.
// Zero fields fall back to default RRF weights; negative values explicitly disable that signal (0.0).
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

// Store is the read-only recall and staleness-check contract consumed by hooks and flows without importing bank.
// CheckStale must never mutate database state so read-only bank handles can safely invoke it.
type Store interface {
	NoteLookup
	Recall(ctx context.Context, req RecallRequest) (RecallResult, error)
	CheckStale(ctx context.Context, resolver graph.Resolver, root string) ([]StaleLink, error)
}

// StaleMarker is optionally implemented by read-write stores to persist staleness flags to disk.
type StaleMarker interface {
	MarkStale(ctx context.Context, resolver graph.Resolver, root string) ([]StaleLink, error)
}

// WorkingStore extends Store with session-scoped working memory shared across workflow stages and loop rounds.
// Implementations must reject an empty sessionID on Remember to prevent accidental cross-run leakage.
type WorkingStore interface {
	Store
	Remember(ctx context.Context, sessionID string, entry Entry) error
	ClearSession(ctx context.Context, sessionID string) error
}

// SessionForker extends WorkingStore with copy-on-write child session scopes for parallel branches and subworkflows.
// Forked child sessions read parent entries plus their own writes, and CommitSession merges them on branch pass.
type SessionForker interface {
	WorkingStore
	ForkSession(parentID, childID string) error
	CommitSession(ctx context.Context, childID, parentID string) error
}

// Relevant keeps a hit that a code link ties to the task, shares two of the query's words (one when the query has
// one), or matches an inferred feedback category with a category trigger term in its text.
func (h RecallHit) Relevant(words []string) bool {
	for _, l := range h.MatchedLinks {
		if l.Kind.IsCode() {
			return true
		}
	}
	if len(words) == 0 {
		return false
	}
	need := min(2, len(words))
	asciiHit := h.isASCII(h.Name) && h.isASCII(h.Description) && h.isASCII(h.Snippet)
	joinedLower := ""
	if !asciiHit {
		joinedLower = strings.ToLower(h.Name + " " + h.Description + " " + h.Snippet)
	}
	var matchedBuf [8]string
	matched := matchedBuf[:0]
	for _, word := range words {
		if h.matchesWord(word, asciiHit, &joinedLower) {
			matched = append(matched, word)
			if len(matched) >= need {
				return true
			}
		}
	}
	if len(matched) == 0 {
		return false
	}
	if h.SemanticScore > 0 {
		return true
	}
	if !h.Category.InferredFor(words) {
		return false
	}
	for _, word := range matched {
		if h.Category.HasTriggerTerm(word) {
			return true
		}
	}
	return false
}

func (h RecallHit) matchesWord(word string, asciiHit bool, joinedLower *string) bool {
	if word == "" {
		return true
	}
	if !asciiHit || strings.IndexByte(word, ' ') >= 0 || !h.isASCII(word) {
		if *joinedLower == "" {
			*joinedLower = strings.ToLower(h.Name + " " + h.Description + " " + h.Snippet)
		}
		return strings.Contains(*joinedLower, word)
	}
	if h.hasASCIIUpper(word) {
		return false
	}
	return h.containsASCIIFold(h.Name, word) || h.containsASCIIFold(h.Description, word) || h.containsASCIIFold(h.Snippet, word)
}

func (RecallHit) hasASCIIUpper(s string) bool {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return true
		}
	}
	return false
}

func (RecallHit) isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func (RecallHit) containsASCIIFold(s, word string) bool {
	wlen := len(word)
	if wlen > len(s) {
		return false
	}
	w0 := word[0]
	if w0 >= 'A' && w0 <= 'Z' {
		w0 += 'a' - 'A'
	}
	limit := len(s) - wlen
	for i := 0; i <= limit; i++ {
		c0 := s[i]
		if c0 >= 'A' && c0 <= 'Z' {
			c0 += 'a' - 'A'
		}
		if c0 != w0 {
			continue
		}
		match := true
		for k := 1; k < wlen; k++ {
			sc, wc := s[i+k], word[k]
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if wc >= 'A' && wc <= 'Z' {
				wc += 'a' - 'A'
			}
			if sc != wc {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
