package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/models"
)

// Authorize sets the provider's auth header and static headers on h. Passthrough leaves client auth untouched.
func Authorize(ctx context.Context, p *Provider, h http.Header) error {
	for k, v := range p.Headers {
		h.Set(k, v)
	}
	cred, err := Credential(ctx, p)
	if errors.Is(err, ErrPassthrough) {
		return nil
	}
	if err != nil {
		return err
	}
	SetCredential(p, h, cred)
	return nil
}

// SetCredential strips every client auth header from h, then sets the provider's auth header from cred.
func SetCredential(p *Provider, h http.Header, cred string) {
	h.Del("Authorization")
	h.Del("X-Api-Key")
	h.Del("X-Goog-Api-Key")
	if p.Auth.Type == AuthNone {
		for k, v := range p.Headers {
			h.Set(k, v)
		}
		return
	}
	switch p.Auth.HeaderStyle() {
	case HeaderXAPIKey:
		h.Set("X-Api-Key", cred)
	case HeaderBearer:
		h.Set("Authorization", "Bearer "+cred)
	}
}

// anthropicOAuthBeta is the header Claude Code's own client sends alongside a setup-token bearer.
const anthropicOAuthBeta = "oauth-2025-04-20"

// LiveModels GETs p's catalog (Databricks endpoints, Anthropic, else OpenAI); ErrPassthrough = no credential.
func LiveModels(ctx context.Context, p *Provider) ([]string, error) {
	entries, err := liveModelEntries(ctx, p)
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.id
	}
	return ids, err
}

// liveModelEntry is one catalog row: the id plus a display name when sent; task and ready are Databricks-only.
type liveModelEntry struct {
	id, name, task, ready, class string
	apiTypes                     []string
	context, output              int
}

func liveModelEntries(ctx context.Context, p *Provider) ([]liveModelEntry, error) {
	url, anthropicDialect, err := catalogURL(p)
	if err != nil {
		return nil, err
	}
	hdr := http.Header{}
	if anthropicDialect {
		hdr.Set("anthropic-version", "2023-06-01")
	}
	status, body, readErr := getCatalog(ctx, p, url, hdr)
	if r, ok := p.Route(ProtocolOpenAI); ok && anthropicDialect && status == http.StatusNotFound {
		url = r + "/models" // a server may list models only on its OpenAI route (a local model server does)
		status, body, readErr = getCatalog(ctx, p, url, http.Header{})
	}
	if err := checkCatalogResponse(url, status, body, readErr); err != nil {
		return nil, err
	}
	if p.Preset == PresetDatabricks && strings.HasSuffix(url, "/api/2.0/serving-endpoints") {
		return decodeServingEndpoints(url, body)
	}
	return decodeModelsList(url, body)
}

// checkCatalogResponse turns a non-200 status or a truncated read into an error.
func checkCatalogResponse(url string, status int, body []byte, readErr error) error {
	if status == 0 {
		return readErr
	}
	if status != http.StatusOK {
		return &catalogStatusError{url: url, status: fmt.Sprintf("%d %s", status, http.StatusText(status)), code: status, body: strings.TrimSpace(string(body))}
	}
	if readErr != nil { // a truncated body must not decode as a complete list
		return fmt.Errorf("read %s: %w", url, readErr)
	}
	return nil
}

const catalogAttempts = 3

// getCatalog GETs the catalog, retrying 429/502/503/504 (an idempotent GET) with Retry-After-aware backoff.
func getCatalog(ctx context.Context, p *Provider, url string, hdr http.Header) (status int, body []byte, err error) {
	status, body, _, err = httpx.Do(ctx, httpx.Call{Client: httpClient(), URL: url, Header: hdr, Limit: 8 << 20, NoRedirect: true,
		Attempts: catalogAttempts, Base: 500 * time.Millisecond, Retry: func(status int) bool { return slices.Contains([]int{429, 502, 503, 504}, status) },
		Authorize: func(h http.Header) error { return authorizeCatalog(ctx, p, h) }})
	return status, body, err
}

// catalogURL picks the model-listing URL for p and whether it speaks the Anthropic dialect.
func catalogURL(p *Provider) (url string, anthropicDialect bool, err error) {
	if host := PresetHost(p.Host); p.Preset == PresetDatabricks && host != "" {
		return host + "/api/2.0/serving-endpoints", false, nil
	}
	if r, ok := p.Route(ProtocolAnthropic); ok {
		return r + "/v1/models", true, nil
	}
	if r, ok := p.Route(ProtocolOpenAI); ok {
		return r + "/models", false, nil
	}
	return "", false, fmt.Errorf("%s has no route that lists models", p.Name)
}

// authorizeCatalog sets the credential headers on a catalog GET: the setup-token for a passthrough provider.
func authorizeCatalog(ctx context.Context, p *Provider, h http.Header) error {
	if p.Auth.Type != AuthCLI {
		return Authorize(ctx, p, h)
	}
	if !anthropicCLIHost(p) {
		return ErrPassthrough
	}
	tok := HeadlessOAuthToken()
	if tok == "" {
		return ErrPassthrough
	}
	h.Set("Authorization", "Bearer "+tok)
	h.Set("anthropic-beta", anthropicOAuthBeta)
	return nil
}

// anthropicCLIHost reports the first-party Anthropic CLI profile whose catalog URL is on api.anthropic.com.
func anthropicCLIHost(p *Provider) bool {
	if p.Provider != "anthropic" || p.Auth.Login != "" {
		return false
	}
	url, _, err := catalogURL(p)
	return err == nil && strings.HasPrefix(url, "https://api.anthropic.com/")
}

// decodeModelsList decodes an Anthropic/OpenAI {"data":[{id,display_name}]} listing.
func decodeModelsList(url string, body []byte) ([]liveModelEntry, error) {
	var doc struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode %s: %w", url, err)
	}
	out := make([]liveModelEntry, len(doc.Data))
	for i, m := range doc.Data {
		out[i] = liveModelEntry{id: m.ID, name: m.DisplayName}
	}
	return out, nil
}

// catalogStatusError is a non-200 catalog GET; ProbeCredential classifies by code, and a 403 by its body's markers.
type catalogStatusError struct {
	url, status, body string
	code              int
}

func (e *catalogStatusError) Error() string {
	return fmt.Sprintf("GET %s: %s: %s", e.url, e.status, redactDetail(e.body))
}

// rejectMarkers are the 403 body fragments that mean the credential itself was refused, not a policy or WAF block.
var rejectMarkers = []string{"invalid_grant", "invalid_client", "invalid_token", "Invalid access token"}

// rejected reports a 401, or a 403 whose body names a refused credential.
func (e *catalogStatusError) rejected() bool {
	if e.code == http.StatusUnauthorized {
		return true
	}
	return e.code == http.StatusForbidden && slices.ContainsFunc(rejectMarkers, func(m string) bool { return strings.Contains(e.body, m) })
}

// decodeServingEndpoints maps a Databricks /api/2.0/serving-endpoints body to catalog rows (name, task, ready).
func decodeServingEndpoints(url string, body []byte) ([]liveModelEntry, error) {
	var doc struct {
		Endpoints []struct {
			Name  string `json:"name"`
			Task  string `json:"task"`
			State struct {
				Ready string `json:"ready"`
			} `json:"state"`
			Config struct {
				Served []struct {
					Foundation struct {
						Description string   `json:"description"`
						ModelClass  string   `json:"model_class"`
						APITypes    []string `json:"api_types"`
					} `json:"foundation_model"`
				} `json:"served_entities"`
			} `json:"config"`
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode %s: %w", url, err)
	}
	out := make([]liveModelEntry, len(doc.Endpoints))
	for i, e := range doc.Endpoints {
		out[i] = liveModelEntry{id: e.Name, task: e.Task, ready: e.State.Ready}
		if len(e.Config.Served) > 0 {
			f := e.Config.Served[0].Foundation
			out[i].class, out[i].apiTypes = f.ModelClass, f.APITypes
			out[i].context, out[i].output = models.ParseLimits(f.Description)
		}
	}
	return out, nil
}

// ProbeCredential's statuses; the vault persists verified and rejected, so the values never change.
const (
	ProbeLogin       = "login"
	ProbeVerified    = "verified"
	ProbeRejected    = "rejected"
	ProbeUnreachable = "unreachable"
	ProbeUnverified  = "unverified"
)

// ProbeCredential makes one authenticated catalog GET to tell a present credential from a working one; never fatal.
func ProbeCredential(ctx context.Context, p *Provider) (status, detail string) {
	if p.Auth.Type == AuthCLI || p.Auth.Login != "" {
		return ProbeLogin, ""
	}
	_, err := LiveModels(ctx, p)
	if err != nil {
		detail = textutil.CapRunes(textutil.FirstLine(err.Error()), 160, "…")
	}
	var se *catalogStatusError
	switch {
	case err == nil:
		return ProbeVerified, ""
	case errors.As(err, &se) && se.rejected():
		return ProbeRejected, detail
	default:
		var ne net.Error
		if errors.As(err, &ne) || strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
			return ProbeUnreachable, detail
		}
		return ProbeUnverified, detail
	}
}

// ModelInfo is one live catalog entry: ID and UseCase are always set, Name and Capabilities blank when unreported.
type ModelInfo struct {
	ID           string
	Name         string
	UseCase      string
	Capabilities string
	Task         string
	Ready        string
	// listing facts from foundation_model: zero means unknown
	APITypes     []string `json:",omitempty"`
	ModelClass   string   `json:",omitempty"`
	ContextToken int      `json:",omitempty"`
	OutputToken  int      `json:",omitempty"`
	Gateway      bool     `json:",omitempty"` // left out of the serving list; the probe or the proxy decides whether AI Gateway serves it
}

// ReadyChat reports a READY llm/v1/chat serving endpoint.
func (m ModelInfo) ReadyChat() bool { return m.Ready == "READY" && m.Task == "llm/v1/chat" }

// ListModels lists p's live catalog with names, use case and capabilities (github: copilot.ListModels).
func ListModels(ctx context.Context, p *Provider) ([]ModelInfo, error) {
	entries, err := liveModelEntries(ctx, p)
	if err != nil {
		return nil, err
	}
	out := make([]ModelInfo, len(entries))
	for i, e := range entries {
		out[i] = entryInfo(e)
	}
	return out, nil
}

// entryInfo is one live entry as a ModelInfo, with a name derived from the id when the catalog sends none.
func entryInfo(e liveModelEntry) ModelInfo {
	name := cmp.Or(e.name, displayName(e.id))
	return ModelInfo{ID: e.id, Name: name, UseCase: models.UseCase(e.id, name), Capabilities: endpointCapabilities(e),
		Task: e.task, Ready: e.ready, APITypes: e.apiTypes, ModelClass: e.class, ContextToken: e.context, OutputToken: e.output}
}

// gatewayModelCap bounds the per-endpoint GETs one listing may add.
const gatewayModelCap = 32

// systemAIPageSize is Unity Catalog's largest page; system.ai holds about 120 models, so one page reads them all.
const systemAIPageSize = 1000

// GatewayModels adds the system.ai chat endpoints a serving list hides; a failed read keeps known as it is.
func GatewayModels(ctx context.Context, p *Provider, known []ModelInfo) []ModelInfo {
	if p.Preset != PresetDatabricks {
		return known
	}
	host := PresetHost(p.Host)
	have := map[string]bool{}
	for _, m := range known {
		have[m.ID] = true
	}
	out, added := known, 0
	for _, name := range systemAIModels(ctx, p, host) {
		if !strings.HasPrefix(name, models.DatabricksPrefix) || have[name] || added == gatewayModelCap {
			continue
		}
		added++
		if info, ok := gatewayEndpoint(ctx, p, host, name); ok {
			out = append(out, info)
		}
	}
	return out
}

// systemAIModels lists the registered model names in Unity Catalog's system.ai schema; nil on any failure.
func systemAIModels(ctx context.Context, p *Provider, host string) []string {
	status, body, err := getCatalog(ctx, p, host+"/api/2.1/unity-catalog/models?catalog_name=system&schema_name=ai&max_results="+
		strconv.Itoa(systemAIPageSize), http.Header{})
	var doc struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"registered_models"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &doc) != nil {
		return nil
	}
	names := make([]string, len(doc.Models))
	for i, m := range doc.Models {
		names[i] = m.Name
	}
	return names
}

// gatewayEndpoint reads one endpoint by name; only a READY chat endpoint counts.
func gatewayEndpoint(ctx context.Context, p *Provider, host, name string) (ModelInfo, bool) {
	u := host + "/api/2.0/serving-endpoints/" + url.PathEscape(name)
	status, body, err := getCatalog(ctx, p, u, http.Header{})
	if err != nil || status != http.StatusOK {
		return ModelInfo{}, false
	}
	entries, err := decodeServingEndpoints(u, []byte(`{"endpoints":[`+string(body)+`]}`))
	if err != nil || len(entries) != 1 {
		return ModelInfo{}, false
	}
	info := entryInfo(entries[0])
	info.Gateway = true
	return info, info.ReadyChat()
}

// endpointCapabilities joins a Databricks endpoint's task and ready state, e.g. "llm/v1/chat · READY"; "" otherwise.
func endpointCapabilities(e liveModelEntry) string {
	return strings.Join(slices.DeleteFunc([]string{e.task, e.ready}, func(s string) bool { return s == "" }), " · ")
}

// displayName derives a name from an id when the catalog sends none: models/gemini-2.5-flash → Gemini 2.5 Flash.
func displayName(id string) string {
	parts := strings.FieldsFunc(strings.TrimPrefix(id, "models/"), func(r rune) bool { return r == '-' || r == '_' })
	for i, w := range parts {
		if w != "" && w[0] >= 'a' && w[0] <= 'z' {
			parts[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(parts, " ")
}

// httpClient is http.DefaultClient (so its Transport stays swappable) with a timeout bounding a hung endpoint.
func httpClient() *http.Client {
	c := *http.DefaultClient
	c.Timeout = 30 * time.Second
	return &c
}
