package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

// Listing limits: a response larger than maxListingBytes or more pages than maxListingPages is refused.
const (
	maxListingBytes = 32 << 20
	maxListingPages = 50
	errBodyBytes    = 4 << 10
	databricksReady = "READY"
)

// dbxListing is the subset of the serving-endpoints list response this package reads; other fields are ignored.
type dbxListing struct {
	Endpoints     []dbxEndpoint `json:"endpoints"`
	NextPageToken string        `json:"next_page_token"`
}

type dbxEndpoint struct {
	Name  string `json:"name"`
	Task  string `json:"task"`
	State struct {
		Ready string `json:"ready"`
	} `json:"state"`
}

// FetchDatabricksServing lists a workspace's serving endpoints; the bearer token is sent only to host, never logged.
func FetchDatabricksServing(
	ctx context.Context, client *http.Client, host, bearerToken string,
) ([]reach.ServedModel, error) {
	base, err := servingURL(host)
	if err != nil {
		return nil, err
	}
	client = httpx.WithSameOriginRedirects(client)
	var models []reach.ServedModel
	pageToken := ""
	for range maxListingPages {
		page, err := fetchDatabricksPage(ctx, client, base, bearerToken, pageToken)
		if err != nil {
			return nil, err
		}
		models = appendEndpoints(models, page.Endpoints)
		if page.NextPageToken == "" || page.NextPageToken == pageToken {
			return models, nil
		}
		pageToken = page.NextPageToken
	}
	return nil, fmt.Errorf("list databricks serving endpoints: more than %d pages", maxListingPages)
}

// servingURL normalizes a workspace host (with or without scheme) to its serving-endpoints list URL.
func servingURL(host string) (*url.URL, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("list databricks serving endpoints: empty host")
	}
	if !strings.Contains(host, "://") {
		host = "https://" + host
	}
	u, err := url.Parse(host)
	if err != nil {
		return nil, errors.New("list databricks serving endpoints: invalid host")
	}
	if u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("list databricks serving endpoints: host needs an http(s) origin")
	}
	path := strings.TrimRight(u.Path, "/") + "/api/2.0/serving-endpoints"
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: path}, nil
}

func fetchDatabricksPage(
	ctx context.Context, client *http.Client, base *url.URL, token, pageToken string,
) (dbxListing, error) {
	u := *base
	if pageToken != "" {
		u.RawQuery = url.Values{"page_token": {pageToken}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return dbxListing{}, errors.New("list databricks serving endpoints: invalid endpoint")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return dbxListing{}, dbxError(ClassifyTransport(err), "list serving endpoints", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return dbxListing{}, listingStatusError(resp, route.ProviderDatabricks, "list serving endpoints")
	}
	var page dbxListing
	err = decodeListing(resp.Body, route.ProviderDatabricks, &page)
	return page, err
}

func dbxError(kind status.ErrorKind, message string, cause error) *ReachError {
	return listingError(route.ProviderDatabricks, kind, message, cause)
}

func listingError(provider route.ProviderID, kind status.ErrorKind, message string, cause error) *ReachError {
	return &ReachError{Kind: kind, Provider: provider, Message: message, Cause: cause}
}

func listingStatusError(resp *http.Response, provider route.ProviderID, what string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyBytes))
	reachErr := NewHTTPError(resp.StatusCode, body, resp.Header.Get("Retry-After"), time.Now())
	reachErr.Provider = provider
	reachErr.Message = what + ": " + reachErr.Message
	return reachErr
}

// decodeListing reads one bounded JSON listing page into page.
func decodeListing(body io.Reader, provider route.ProviderID, page any) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxListingBytes+1))
	if err != nil {
		return listingError(provider, ClassifyTransport(err), "read listing", httpx.SafeError(err))
	}
	if len(raw) > maxListingBytes {
		return fmt.Errorf("list %s models: response exceeds %d bytes", provider, maxListingBytes)
	}
	if err := json.Unmarshal(raw, page); err != nil {
		return listingError(provider, status.ErrSchema, "invalid JSON listing", nil)
	}
	return nil
}

// appendEndpoints keeps chat-capable endpoints with valid model names; embeddings and malformed names are dropped.
func appendEndpoints(models []reach.ServedModel, endpoints []dbxEndpoint) []reach.ServedModel {
	for _, ep := range endpoints {
		rawID := route.ModelID(strings.TrimSpace(ep.Name))
		if !rawID.Valid() || strings.Contains(strings.ToLower(ep.Task), "embedding") {
			continue
		}
		id := rawID
		if plain := route.ModelID(strings.TrimPrefix(string(rawID), "databricks-")); plain != rawID && plain.Valid() {
			id = plain
		}
		family := modelFamily(string(rawID))
		ready := strings.TrimSpace(ep.State.Ready)
		models = append(models, reach.ServedModel{
			ID:        id,
			Served:    rawID,
			Family:    family,
			Wire:      databricksWire(family, ep.Task),
			Task:      strings.TrimSpace(ep.Task),
			Reasoning: reasoningModel(string(rawID)),
			Ready:     strings.EqualFold(ready, databricksReady),
			State:     ready,
		})
	}
	return models
}

// modelFamily names the vendor family from the endpoint name; unknown names have no family.
func modelFamily(name string) string {
	lower := strings.ToLower(name)
	for _, family := range []string{
		"claude", "gpt", "gemini", "llama", "qwen", "gemma", "kimi", "glm", "grok", "mistral", "mixtral", "dbrx",
	} {
		if strings.Contains(lower, family) {
			return family
		}
	}
	if strings.Contains(lower, "-o1") || strings.Contains(lower, "-o3") || strings.Contains(lower, "-o4") {
		return "gpt"
	}
	return ""
}

// databricksWire picks the dialect: Claude Messages, Gemini native, responses tasks, else OpenAI chat.
func databricksWire(family, task string) route.Wire {
	task = strings.ToLower(task)
	switch {
	case family == "claude":
		return route.WireAnthropic
	case family == "gemini":
		return route.WireGemini
	case strings.Contains(task, "responses"):
		return route.WireResponses
	case strings.HasPrefix(task, "llm/") || family != "":
		return route.WireOpenAI
	}
	return route.WireInvocations
}

// reasoningModel flags model generations known to expose extended reasoning; unknown names report false.
func reasoningModel(name string) bool {
	lower := strings.ToLower(name)
	for _, marker := range []string{
		"claude-fable", "claude-opus-5", "claude-sonnet-5", "claude-haiku-5",
		"claude-opus-4", "claude-sonnet-4", "claude-3-7", "claude-haiku-4",
		"gpt-6", "gpt-5", "-o1", "-o3", "-o4",
		"gemini-4", "gemini-3", "gemini-2-5", "gemini-2.5",
		"qwen4", "qwen3", "kimi-k3", "glm-5",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
