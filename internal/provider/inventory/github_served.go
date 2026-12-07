package inventory

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

// githubEnabled is the policy state of a model the account may call; a row without a policy is callable too.
const githubEnabled = "enabled"

// ghListing is the subset of the Copilot /models response this package reads; other fields are ignored.
type ghListing struct {
	Data []ghModel `json:"data"`
}

type ghModel struct {
	ID           string `json:"id"`
	Vendor       string `json:"vendor"`
	Capabilities struct {
		Type string `json:"type"`
	} `json:"capabilities"`
	Policy *struct {
		State string `json:"state"`
	} `json:"policy"`
	Endpoints []string `json:"supported_endpoints"`
}

// githubEndpointWires maps a Copilot endpoint path to its wire, in preference order: chat first, as Claude is proven.
var githubEndpointWires = []struct {
	path string
	wire route.Wire
}{
	{"/chat/completions", route.WireOpenAI},
	{"/responses", route.WireResponses},
	{"/v1/messages", route.WireAnthropic},
}

// FetchGitHubModels lists the models a Copilot login may call at baseURL; the token is sent only there, never logged.
func FetchGitHubModels(
	ctx context.Context, client *http.Client, baseURL, bearerToken string, headers map[string]string,
) ([]reach.ServedModel, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return nil, errors.New("list github models: base URL needs an http(s) origin")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, errors.New("list github models: invalid endpoint")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Accept", "application/json")
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := httpx.WithSameOriginRedirects(client).Do(req)
	if err != nil {
		return nil, listingError(route.ProviderGitHub, ClassifyTransport(err), "list models", httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, listingStatusError(resp, route.ProviderGitHub, "list models")
	}
	var page ghListing
	if err := decodeListing(resp.Body, route.ProviderGitHub, &page); err != nil {
		return nil, err
	}
	return githubServed(page.Data), nil
}

// githubServed keeps chat rows with a valid id and a known endpoint (or none listed); Ready follows the policy.
func githubServed(rows []ghModel) []reach.ServedModel {
	var models []reach.ServedModel
	for _, row := range rows {
		id := route.ModelID(strings.TrimSpace(row.ID))
		wire, known := githubWire(row.Endpoints)
		if !id.Valid() || !known || (row.Capabilities.Type != "" && row.Capabilities.Type != "chat") {
			continue
		}
		state := ""
		if row.Policy != nil {
			state = strings.TrimSpace(row.Policy.State)
		}
		models = append(models, reach.ServedModel{
			ID:        id,
			Family:    modelFamily(string(id)),
			Wire:      wire,
			Reasoning: reasoningModel(string(id)),
			Ready:     state == "" || strings.EqualFold(state, githubEnabled),
			State:     state,
		})
	}
	return models
}

// githubWire picks the preferred wire among a row's endpoints; a row listing none is a legacy chat model.
func githubWire(endpoints []string) (route.Wire, bool) {
	if len(endpoints) == 0 {
		return route.WireOpenAI, true
	}
	for _, ew := range githubEndpointWires {
		if slices.Contains(endpoints, ew.path) {
			return ew.wire, true
		}
	}
	return "", false
}
