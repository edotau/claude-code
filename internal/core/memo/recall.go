package memo

import (
	"context"

	"github.com/edotau/claude-code/internal/core/graph"
)

// RecallRequest specifies a lexical, graph-scoped and repo-scoped memory recall query.
type RecallRequest struct {
	Query         string         `json:"query,omitempty"`
	Repo          string         `json:"repo,omitempty"`
	Project       string         `json:"project,omitempty"`
	ActivePaths   []string       `json:"active_paths,omitempty"`
	ActiveSymbols []graph.NodeID `json:"active_symbols,omitempty"`
	Keywords      []string       `json:"keywords,omitempty"`
	Limit         int            `json:"limit,omitempty"`
	MaxBytes      int            `json:"max_bytes,omitempty"`
	IncludeStale  bool           `json:"include_stale,omitempty"`
}

// RecallHit is one ranked memory note or entry returned by a recall query.
type RecallHit struct {
	DocID        DocID     `json:"doc_id"`
	Path         string    `json:"path"`
	Name         string    `json:"name"`
	Description  string    `json:"description,omitempty"`
	Snippet      string    `json:"snippet,omitempty"`
	Score        float64   `json:"score"`
	LexScore     float64   `json:"lex_score,omitempty"`
	GraphScore   float64   `json:"graph_score,omitempty"`
	ScopeScore   float64   `json:"scope_score,omitempty"`
	MatchedLinks []LinkRef `json:"matched_links,omitempty"`
	Stale        bool      `json:"stale,omitempty"`
}

// RecallResult holds the ranked hits and budget metadata for a RecallRequest.
type RecallResult struct {
	Request    RecallRequest `json:"request"`
	Hits       []RecallHit   `json:"hits,omitempty"`
	TotalBytes int           `json:"total_bytes"`
	Truncated  bool          `json:"truncated,omitempty"`
	Notes      []string      `json:"notes,omitempty"`
}

// NoteLookup resolves codegraph node ids to linked memory notes (used by graph impact --with-notes).
type NoteLookup interface {
	NotesFor(ctx context.Context, nodes []graph.NodeID) ([]IndexRow, error)
}

// Store is the read and staleness-check contract consumed by hooks and flows without importing bank.
type Store interface {
	NoteLookup
	Recall(ctx context.Context, req RecallRequest) (RecallResult, error)
	CheckStale(ctx context.Context, resolver graph.Resolver, root string) ([]StaleLink, error)
}
