// Package web provides Tavily web search and bounded HTTP page fetching with HTML-to-text extraction.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

const (
	// DefaultEndpoint is the default Tavily search endpoint.
	DefaultEndpoint = "https://api.tavily.com/search"
	// DefaultMaxResults is the default number of search hits requested when MaxResults is unset.
	DefaultMaxResults = 5
	// DefaultTopic is the default search topic when Topic is unset.
	DefaultTopic = "general"
	// DefaultDepth is the default search depth when Depth is unset.
	DefaultDepth = "basic"

	defaultSearchTimeout = 30 * time.Second
)

// SearchRequest configures a Tavily web search query.
type SearchRequest struct {
	Query          string   `json:"query"`
	MaxResults     int      `json:"max_results,omitempty"`
	Topic          string   `json:"topic,omitempty"`
	Depth          string   `json:"search_depth,omitempty"`
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	IncludeAnswer  bool     `json:"include_answer,omitempty"`
}

// SearchHit represents a single search result returned by Tavily.
type SearchHit struct {
	Title     string  `json:"title"`
	URL       string  `json:"url"`
	Content   string  `json:"content"`
	Score     float64 `json:"score"`
	Published string  `json:"published_date,omitempty"`
}

// SearchResponse holds the synthesized answer and ranked hits for a search query.
type SearchResponse struct {
	Provider string      `json:"provider,omitempty"`
	Query    string      `json:"query"`
	Answer   string      `json:"answer,omitempty"`
	Results  []SearchHit `json:"results"`
}

// Client executes web search queries against a Tavily-compatible HTTP endpoint.
type Client struct {
	APIKey   string
	Endpoint string
	HTTP     *http.Client
}

type tavilyPayload struct {
	Query          string   `json:"query"`
	MaxResults     int      `json:"max_results"`
	Topic          string   `json:"topic"`
	Depth          string   `json:"search_depth"`
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	IncludeAnswer  bool     `json:"include_answer"`
}

// Name returns the Tavily provider identifier.
func (c *Client) Name() string { return "tavily" }

// NewClient constructs a Tavily search client backed by httpx.NewClient.
func NewClient(apiKey string) *Client {
	return &Client{
		APIKey:   strings.TrimSpace(apiKey),
		Endpoint: DefaultEndpoint,
		HTTP:     httpx.NewClient(httpx.Options{Timeout: defaultSearchTimeout}),
	}
}

// Search sends a search request to the configured endpoint and decodes the response.
func (c *Client) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if c == nil || strings.TrimSpace(c.APIKey) == "" {
		return SearchResponse{}, errors.New("tavily api key is required")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResponse{}, errors.New("search query cannot be empty")
	}
	body, err := encodeSearchPayload(req, query)
	if err != nil {
		return SearchResponse{}, err
	}
	httpReq, err := c.newHTTPRequest(ctx, body)
	if err != nil {
		return SearchResponse{}, err
	}
	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("tavily search request: %w", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeSearchResponse(resp, query)
}

func encodeSearchPayload(req SearchRequest, query string) ([]byte, error) {
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultMaxResults
	}
	topic := strings.TrimSpace(req.Topic)
	if topic == "" {
		topic = DefaultTopic
	}
	depth := strings.TrimSpace(req.Depth)
	if depth == "" {
		depth = DefaultDepth
	}
	payload := tavilyPayload{
		Query:          query,
		MaxResults:     maxResults,
		Topic:          topic,
		Depth:          depth,
		IncludeDomains: req.IncludeDomains,
		ExcludeDomains: req.ExcludeDomains,
		IncludeAnswer:  req.IncludeAnswer,
	}
	return json.Marshal(payload)
}

func (c *Client) newHTTPRequest(ctx context.Context, body []byte) (*http.Request, error) {
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("build search request: invalid endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.APIKey))
	return req, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return httpx.WithSameOriginRedirects(c.HTTP)
	}
	return httpx.NewClient(httpx.Options{Timeout: defaultSearchTimeout})
}

func decodeSearchResponse(resp *http.Response, fallbackQuery string) (SearchResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, DefaultMaxBytes))
	if err != nil {
		return SearchResponse{}, fmt.Errorf("read search response: %w", httpx.SafeError(err))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return SearchResponse{}, fmt.Errorf("tavily search status %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var out SearchResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return SearchResponse{}, errors.New("decode search response: invalid JSON response")
	}
	if out.Query == "" {
		out.Query = fallbackQuery
	}
	out.Provider = "tavily"
	return out, nil
}
