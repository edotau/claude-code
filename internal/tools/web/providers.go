package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// DefaultBraveEndpoint is the Brave Web Search REST API endpoint.
const DefaultBraveEndpoint = "https://api.search.brave.com/res/v1/web/search"

// DefaultResearchPageBytes and DefaultResearchTotalBytes cap extracted page text in Research.
const (
	DefaultResearchFetchTop   = 3
	DefaultResearchPageBytes  = 8192
	DefaultResearchTotalBytes = 32768
)

// Searcher is one web search provider (Tavily, Brave, or a fallback Chain).
type Searcher interface {
	Name() string
	Search(ctx context.Context, req SearchRequest) (SearchResponse, error)
}

// BraveClient executes web search queries against the Brave Search API.
type BraveClient struct {
	APIKey   string
	Endpoint string
	HTTP     *http.Client
}

// NewBraveClient constructs a Brave Search client backed by httpx.NewClient.
func NewBraveClient(apiKey string) *BraveClient {
	return &BraveClient{
		APIKey:   strings.TrimSpace(apiKey),
		Endpoint: DefaultBraveEndpoint,
		HTTP:     httpx.NewClient(httpx.Options{Timeout: defaultSearchTimeout}),
	}
}

// Name returns the Brave provider identifier.
func (c *BraveClient) Name() string { return "brave" }

// Search sends a GET query to Brave Search and normalizes results into SearchResponse.
func (c *BraveClient) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if c == nil || strings.TrimSpace(c.APIKey) == "" {
		return SearchResponse{}, errors.New("brave api key is required")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResponse{}, errors.New("search query cannot be empty")
	}
	httpReq, err := c.buildRequest(ctx, req, query)
	if err != nil {
		return SearchResponse{}, err
	}
	client := c.HTTP
	if client == nil {
		client = httpx.NewClient(httpx.Options{Timeout: defaultSearchTimeout})
	}
	resp, err := httpx.WithSameOriginRedirects(client).Do(httpReq)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("brave search request: %w", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeBraveResponse(resp, query)
}

func (c *BraveClient) buildRequest(ctx context.Context, req SearchRequest, query string) (*http.Request, error) {
	endpoint := strings.TrimSpace(c.Endpoint)
	if endpoint == "" {
		endpoint = DefaultBraveEndpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("build brave request: invalid endpoint")
	}
	q := parsed.Query()
	q.Set("q", composeBraveQuery(query, req.IncludeDomains, req.ExcludeDomains))
	count := req.MaxResults
	if count <= 0 {
		count = DefaultMaxResults
	}
	q.Set("count", strconv.Itoa(min(count, 20)))
	if strings.EqualFold(strings.TrimSpace(req.Topic), "news") {
		q.Set("freshness", "pw")
	}
	parsed.RawQuery = q.Encode()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, errors.New("build brave request: invalid url")
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("X-Subscription-Token", strings.TrimSpace(c.APIKey))
	return httpReq, nil
}

func composeBraveQuery(query string, include, exclude []string) string {
	var parts []string
	parts = append(parts, query)
	for _, d := range include {
		if d = strings.TrimSpace(d); d != "" {
			parts = append(parts, "site:"+d)
		}
	}
	for _, d := range exclude {
		if d = strings.TrimSpace(d); d != "" {
			parts = append(parts, "-site:"+d)
		}
	}
	return strings.Join(parts, " ")
}

func decodeBraveResponse(resp *http.Response, query string) (SearchResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, DefaultMaxBytes))
	if err != nil {
		return SearchResponse{}, fmt.Errorf("read brave response: %w", httpx.SafeError(err))
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return SearchResponse{}, fmt.Errorf("brave search status %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var wire struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				Age         string `json:"age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return SearchResponse{}, errors.New("decode brave response: invalid JSON response")
	}
	hits := make([]SearchHit, 0, len(wire.Web.Results))
	for i, r := range wire.Web.Results {
		hits = append(hits, SearchHit{
			Title:     r.Title,
			URL:       r.URL,
			Content:   r.Description,
			Score:     1.0 / float64(i+1),
			Published: r.Age,
		})
	}
	return SearchResponse{Provider: "brave", Query: query, Results: hits}, nil
}

// Chain tries search providers in order, falling back on error until one succeeds.
type Chain struct {
	providers []Searcher
}

// NewChain builds an ordered fallback chain of non-nil search providers.
func NewChain(providers ...Searcher) *Chain {
	kept := make([]Searcher, 0, len(providers))
	for _, p := range providers {
		if p != nil {
			kept = append(kept, p)
		}
	}
	return &Chain{providers: kept}
}

// Name reports the ordered chain of provider names.
func (c *Chain) Name() string {
	if c == nil {
		return ""
	}
	names := make([]string, len(c.providers))
	for i, p := range c.providers {
		names[i] = p.Name()
	}
	return strings.Join(names, ",")
}

// Search attempts each configured provider in order, returning the first successful response.
func (c *Chain) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if c == nil || len(c.providers) == 0 {
		return SearchResponse{}, errors.New("no web search providers configured")
	}
	var errs []error
	for _, p := range c.providers {
		if err := ctx.Err(); err != nil {
			return SearchResponse{}, err
		}
		resp, err := p.Search(ctx, req)
		if err == nil {
			if resp.Provider == "" {
				resp.Provider = p.Name()
			}
			return resp, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", p.Name(), err))
	}
	return SearchResponse{}, errors.Join(errs...)
}

type cacheEntry struct {
	resp    SearchResponse
	expires time.Time
}

// CachedSearcher wraps any Searcher with an in-memory TTL cache for repeated queries.
type CachedSearcher struct {
	base    Searcher
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]cacheEntry
}

// NewCachedSearcher caches identical SearchRequests for ttl; non-positive ttl disables caching.
func NewCachedSearcher(base Searcher, ttl time.Duration) *CachedSearcher {
	return &CachedSearcher{base: base, ttl: ttl, entries: map[string]cacheEntry{}}
}

// Name forwards the wrapped provider name.
func (c *CachedSearcher) Name() string {
	if c == nil || c.base == nil {
		return ""
	}
	return c.base.Name()
}

// Search returns a cached response when fresh, otherwise queries base and stores the result.
func (c *CachedSearcher) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if c == nil || c.base == nil {
		return SearchResponse{}, errors.New("cached searcher has no base provider")
	}
	if c.ttl <= 0 {
		return c.base.Search(ctx, req)
	}
	keyBytes, err := json.Marshal(req)
	if err != nil {
		return c.base.Search(ctx, req)
	}
	key := string(keyBytes)
	now := time.Now()
	c.mu.Lock()
	if hit, ok := c.entries[key]; ok && now.Before(hit.expires) {
		cp := cloneSearchResponse(hit.resp)
		c.mu.Unlock()
		return cp, nil
	}
	c.mu.Unlock()
	resp, err := c.base.Search(ctx, req)
	if err != nil {
		return resp, err
	}
	storedAt := time.Now()
	c.mu.Lock()
	for k, e := range c.entries {
		if !storedAt.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	c.entries[key] = cacheEntry{resp: cloneSearchResponse(resp), expires: storedAt.Add(c.ttl)}
	c.mu.Unlock()
	return resp, nil
}

func cloneSearchResponse(r SearchResponse) SearchResponse {
	r.Results = slices.Clone(r.Results)
	return r
}

// ResearchRequest configures a single-call search followed by parallel top-K page extraction.
type ResearchRequest struct {
	Search        SearchRequest `json:"search"`
	FetchTop      int           `json:"fetch_top,omitempty"`
	MaxPageBytes  int           `json:"max_page_bytes,omitempty"`
	MaxTotalBytes int           `json:"max_total_bytes,omitempty"`
	Concurrency   int           `json:"concurrency,omitempty"`
}

// ResearchPage pairs one ranked search hit with its fetched page text or fetch error.
type ResearchPage struct {
	Hit   SearchHit `json:"hit"`
	Page  *Page     `json:"page,omitempty"`
	Error string    `json:"error,omitempty"`
}

// ResearchResponse combines the search response with bounded parallel page extracts.
type ResearchResponse struct {
	Provider string         `json:"provider"`
	Query    string         `json:"query"`
	Answer   string         `json:"answer"`
	Pages    []ResearchPage `json:"pages"`
}

// Research runs Search then fetches up to FetchTop result URLs in parallel within byte budgets.
func Research(ctx context.Context, searcher Searcher, httpClient *http.Client, req ResearchRequest) (ResearchResponse, error) {
	if searcher == nil {
		return ResearchResponse{}, errors.New("research requires a web search provider")
	}
	searchResp, err := searcher.Search(ctx, req.Search)
	if err != nil {
		return ResearchResponse{}, err
	}
	top := req.FetchTop
	if top <= 0 {
		top = DefaultResearchFetchTop
	}
	pageCap := req.MaxPageBytes
	if pageCap <= 0 {
		pageCap = DefaultResearchPageBytes
	}
	totalCap := req.MaxTotalBytes
	if totalCap <= 0 {
		totalCap = DefaultResearchTotalBytes
	}
	limit := min(top, len(searchResp.Results))
	conc := req.Concurrency
	if conc <= 0 {
		conc = min(4, max(1, limit))
	}
	client := httpClient
	if client == nil {
		client = httpx.NewClient(httpx.Options{Timeout: defaultFetchTimeout})
	}
	// HTML markup typically expands extracted text 4-8x; cap raw reads to avoid fetching 2 MiB for 8 KiB.
	const researchHTMLHeadroom = 8
	fetchCap := min(int64(pageCap)*researchHTMLHeadroom, DefaultMaxBytes)
	fetched, _ := parallel.Map(context.WithoutCancel(ctx), conc, searchResp.Results[:limit], func(_ context.Context, hit SearchHit) (ResearchPage, error) {
		p, fetchErr := Fetch(ctx, client, hit.URL, fetchCap)
		if fetchErr != nil {
			return ResearchPage{Hit: hit, Error: fetchErr.Error()}, nil
		}
		if len(p.Content) > pageCap {
			p.Content = textx.Truncate(p.Content, pageCap)
			p.Truncated = true
		}
		return ResearchPage{Hit: hit, Page: &p}, nil
	})
	if err := ctx.Err(); err != nil {
		return ResearchResponse{}, err
	}
	return packResearch(searchResp, fetched, totalCap), nil
}

func packResearch(searchResp SearchResponse, fetched []ResearchPage, totalCap int) ResearchResponse {
	remaining := totalCap
	pages := make([]ResearchPage, 0, len(searchResp.Results))
	for _, rp := range fetched {
		if rp.Page != nil {
			if remaining <= 0 {
				if len(rp.Page.Content) > 0 {
					rp.Page.Content = ""
					rp.Page.Truncated = true
				}
			} else if len(rp.Page.Content) > remaining {
				rp.Page.Content = textx.Truncate(rp.Page.Content, remaining)
				rp.Page.Truncated = true
			}
			remaining -= len(rp.Page.Content)
		}
		pages = append(pages, rp)
	}
	for _, hit := range searchResp.Results[len(fetched):] {
		pages = append(pages, ResearchPage{Hit: hit})
	}
	return ResearchResponse{
		Provider: searchResp.Provider,
		Query:    searchResp.Query,
		Answer:   searchResp.Answer,
		Pages:    pages,
	}
}
