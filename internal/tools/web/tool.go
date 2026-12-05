package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/edotau/claude-code/internal/core/capability"
)

const (
	// ToolNameSearch is the canonical FunctionTool name for multi-provider web search.
	ToolNameSearch = "web.search"
	// ToolNameFetch is the canonical FunctionTool name for bounded page fetching.
	ToolNameFetch = "web.fetch"
	// ToolNameResearch is the canonical FunctionTool name for parallel search-then-fetch research.
	ToolNameResearch = "web.research"
)

// SearchTool adapts any Searcher to capability.FunctionTool with structured error classification.
type SearchTool struct {
	searcher Searcher
}

// NewSearchTool constructs a capability.FunctionTool backed by searcher (Tavily, Brave, or a Chain).
func NewSearchTool(searcher Searcher) *SearchTool { return &SearchTool{searcher: searcher} }

// Name returns ToolNameSearch.
func (t *SearchTool) Name() string { return ToolNameSearch }

// Spec declares the read-only web search tool contract.
func (t *SearchTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameSearch,
		Description: "Multi-provider web search with Tavily/Brave fallback and TTL cache",
		Access:      capability.AccessNetwork,
		Idempotent:  true,
		Cacheable:   true,
	}
}

// InputSchema returns the JSON Schema for SearchTool arguments.
func (t *SearchTool) InputSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"query"},
		"properties": map[string]any{
			"query":           map[string]any{"type": "string"},
			"provider":        map[string]any{"type": "string"},
			"max_results":     map[string]any{"type": "integer"},
			"topic":           map[string]any{"type": "string", "enum": []string{"general", "news"}},
			"search_depth":    map[string]any{"type": "string", "enum": []string{"basic", "advanced"}},
			"include_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"exclude_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"include_answer":  map[string]any{"type": "boolean"},
		},
	}
}

// Call executes Search with decoded JSON map arguments and returns a normalized result map.
func (t *SearchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	if t == nil || t.searcher == nil {
		return nil, &capability.ToolError{
			Code:       capability.ErrUnavailable,
			Tool:       ToolNameSearch,
			Message:    "no web search provider configured",
			Suggestion: "set TAVILY_API_KEY or BRAVE_API_KEY via 'claude-code vault set'",
		}
	}
	var req SearchRequest
	if err := decodeToolArgs(ToolNameSearch, args, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameSearch, Message: "missing required argument 'query'",
		}
	}
	resp, err := t.searcher.Search(ctx, req)
	if err != nil {
		return nil, classifyWebError(ToolNameSearch, err)
	}
	return encodeToolResult(ToolNameSearch, resp)
}

// FetchTool adapts bounded HTTP page extraction to capability.FunctionTool.
type FetchTool struct {
	http *http.Client
}

// NewFetchTool constructs a capability.FunctionTool for bounded HTTP page fetching.
func NewFetchTool(client *http.Client) *FetchTool { return &FetchTool{http: client} }

// Name returns ToolNameFetch.
func (t *FetchTool) Name() string { return ToolNameFetch }

// Spec declares the read-only page fetch tool contract.
func (t *FetchTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameFetch,
		Description: "Bounded HTTP page fetch with HTML-to-text extraction",
		Access:      capability.AccessNetwork,
		Idempotent:  true,
		Cacheable:   true,
	}
}

// InputSchema returns the JSON Schema for FetchTool arguments.
func (t *FetchTool) InputSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"url"},
		"properties": map[string]any{
			"url":       map[string]any{"type": "string"},
			"max_bytes": map[string]any{"type": "integer"},
		},
	}
}

// Call fetches the requested URL and returns the extracted Page as a JSON map.
func (t *FetchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	var in struct {
		URL      string `json:"url"`
		MaxBytes int64  `json:"max_bytes"`
	}
	if err := decodeToolArgs(ToolNameFetch, args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.URL) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameFetch, Message: "missing required argument 'url'",
		}
	}
	var client *http.Client
	if t != nil {
		client = t.http
	}
	page, err := Fetch(ctx, client, in.URL, in.MaxBytes)
	if err != nil {
		return nil, classifyWebError(ToolNameFetch, err)
	}
	return encodeToolResult(ToolNameFetch, page)
}

// ResearchTool adapts parallel search-then-fetch research to capability.FunctionTool.
type ResearchTool struct {
	searcher Searcher
	http     *http.Client
}

// NewResearchTool constructs a capability.FunctionTool for search plus parallel top-K extraction.
func NewResearchTool(searcher Searcher, client *http.Client) *ResearchTool {
	return &ResearchTool{searcher: searcher, http: client}
}

// Name returns ToolNameResearch.
func (t *ResearchTool) Name() string { return ToolNameResearch }

// Spec declares the read-only parallel research tool contract.
func (t *ResearchTool) Spec() capability.ToolSpec {
	return capability.ToolSpec{
		Name:        ToolNameResearch,
		Description: "Search followed by parallel bounded top-K page extraction",
		Access:      capability.AccessNetwork,
		Idempotent:  true,
		Cacheable:   true,
	}
}

// InputSchema returns the JSON Schema for ResearchTool arguments.
func (t *ResearchTool) InputSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"query"},
		"properties": map[string]any{
			"query":           map[string]any{"type": "string"},
			"provider":        map[string]any{"type": "string"},
			"max_results":     map[string]any{"type": "integer"},
			"fetch_top":       map[string]any{"type": "integer"},
			"max_page_bytes":  map[string]any{"type": "integer"},
			"max_total_bytes": map[string]any{"type": "integer"},
			"topic":           map[string]any{"type": "string"},
			"search_depth":    map[string]any{"type": "string"},
			"include_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"exclude_domains": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"include_answer":  map[string]any{"type": "boolean"},
		},
	}
}

// Call executes Search and parallel top-K Fetch, returning ResearchResponse as a JSON map.
func (t *ResearchTool) Call(ctx context.Context, args map[string]any) (map[string]any, error) {
	if t == nil || t.searcher == nil {
		return nil, &capability.ToolError{
			Code:       capability.ErrUnavailable,
			Tool:       ToolNameResearch,
			Message:    "no web search provider configured",
			Suggestion: "set TAVILY_API_KEY or BRAVE_API_KEY via 'claude-code vault set'",
		}
	}
	var in struct {
		SearchRequest
		FetchTop      int `json:"fetch_top"`
		MaxPageBytes  int `json:"max_page_bytes"`
		MaxTotalBytes int `json:"max_total_bytes"`
	}
	if err := decodeToolArgs(ToolNameResearch, args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return nil, &capability.ToolError{
			Code: capability.ErrInvalidArgs, Tool: ToolNameResearch, Message: "missing required argument 'query'",
		}
	}
	resp, err := Research(ctx, t.searcher, t.http, ResearchRequest{
		Search: in.SearchRequest, FetchTop: in.FetchTop,
		MaxPageBytes: in.MaxPageBytes, MaxTotalBytes: in.MaxTotalBytes,
	})
	if err != nil {
		return nil, classifyWebError(ToolNameResearch, err)
	}
	return encodeToolResult(ToolNameResearch, resp)
}

func decodeToolArgs(tool string, args map[string]any, dst any) error {
	if len(args) == 0 {
		return nil
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "encode args", Inner: err}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return &capability.ToolError{Code: capability.ErrInvalidArgs, Tool: tool, Message: "decode args", Inner: err}
	}
	return nil
}

func encodeToolResult(tool string, val any) (map[string]any, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "encode result", Inner: err}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: "decode result", Inner: err}
	}
	return out, nil
}

func classifyWebError(tool string, err error) error {
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(lower, "timeout"):
		return &capability.ToolError{Code: capability.ErrTimeout, Tool: tool, Message: msg, Inner: err}
	case strings.Contains(lower, "status 429") || strings.Contains(lower, "rate limit"):
		return &capability.ToolError{
			Code: capability.ErrRateLimit, Tool: tool, Message: msg,
			Suggestion: "retry with backoff or configure a second search provider key", Inner: err,
		}
	case strings.Contains(lower, "api key is required") || strings.Contains(lower, "status 401") || strings.Contains(lower, "status 403"):
		return &capability.ToolError{
			Code: capability.ErrAuth, Tool: tool, Message: msg,
			Suggestion: "verify TAVILY_API_KEY or BRAVE_API_KEY via 'claude-code vault set'", Inner: err,
		}
	case strings.Contains(lower, "status 5"):
		return &capability.ToolError{Code: capability.ErrTransient, Tool: tool, Message: msg, Inner: err}
	default:
		return &capability.ToolError{Code: capability.ErrExecute, Tool: tool, Message: msg, Inner: err}
	}
}
