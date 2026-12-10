package inventory

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

// anthropicPages bounds the /v1/models walk; a listing is a few dozen rows, so a longer walk is a server loop.
const anthropicPages = 10

// anthropicListing is the subset of the Anthropic /v1/models page this package reads.
type anthropicListing struct {
	Data []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"data"`
	HasMore bool   `json:"has_more"`
	LastID  string `json:"last_id"`
}

// AnthropicAuth is how one login authenticates: the header and its value prefix from the profile's auth spec.
type AnthropicAuth struct {
	Header string            // "x-api-key" or "Authorization"
	Prefix string            // "Bearer" for a sign-in token, "" for an API key
	Token  string            // secret: sent only to baseURL, never logged
	Extra  map[string]string // profile headers, such as the sign-in beta header
}

// FetchAnthropicModels lists the models one Anthropic login may call at baseURL, following has_more pages.
func FetchAnthropicModels(ctx context.Context, client *http.Client, baseURL string, a AnthropicAuth) ([]reach.ServedModel, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return nil, errors.New("list anthropic models: base URL needs an http(s) origin")
	}
	var out []reach.ServedModel
	after := ""
	for range anthropicPages {
		page, err := anthropicPage(ctx, client, base, after, a)
		if err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if m.ID != "" && (m.Type == "" || m.Type == "model") {
				out = append(out, reach.ServedModel{
					ID: catalogID(m.ID), Served: route.ModelID(m.ID), Family: "claude", Wire: route.WireAnthropic, Ready: true,
				})
			}
		}
		if !page.HasMore || page.LastID == "" {
			return out, nil
		}
		after = page.LastID
	}
	return out, nil
}

// catalogID drops a trailing -YYYYMMDD snapshot date ("claude-haiku-4-5-20251001" -> "claude-haiku-4-5"), the
// catalog's spelling; the listing's own id stays as Served.
func catalogID(id string) route.ModelID {
	if i := strings.LastIndexByte(id, '-'); i > 0 && len(id)-i == 9 && strings.Trim(id[i+1:], "0123456789") == "" {
		return route.ModelID(id[:i])
	}
	return route.ModelID(id)
}

func anthropicPage(ctx context.Context, client *http.Client, base, after string, a AnthropicAuth) (anthropicListing, error) {
	q := url.Values{"limit": {"1000"}}
	if after != "" {
		q.Set("after_id", after)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/models?"+q.Encode(), nil)
	if err != nil {
		return anthropicListing{}, errors.New("list anthropic models: invalid endpoint")
	}
	for name, value := range a.Extra {
		req.Header.Set(name, value)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	value := a.Token
	if a.Prefix != "" {
		value = a.Prefix + " " + a.Token
	}
	req.Header.Set(a.Header, value)
	resp, err := httpx.WithSameOriginRedirects(client).Do(req)
	if err != nil {
		return anthropicListing{}, listingError(route.ProviderAnthropic, ClassifyTransport(err), "list models", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return anthropicListing{}, listingStatusError(resp, route.ProviderAnthropic, "list models")
	}
	var page anthropicListing
	err = decodeListing(resp.Body, route.ProviderAnthropic, &page)
	return page, err
}
