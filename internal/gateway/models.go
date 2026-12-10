package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

// modelRowsSchema is the layout of `gateway models --format json`.
const modelRowsSchema = 1

// modelRow is one served model of one login: the one row shape for a model list, keyed by provider, profile and host.
type modelRow struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Host     string           `json:"host,omitempty"`
	ModelID  route.ModelID    `json:"model_id"`
	Served   route.ModelID    `json:"served"`
	Wire     route.Wire       `json:"wire"`
	Ready    bool             `json:"ready"`
	State    string           `json:"state,omitempty"`
	Fresh    bool             `json:"fresh"`
	Task     string           `json:"task,omitempty"` // the listing's task type; a value without "chat" is not a chat model
	Limits   *modelLimits     `json:"limits,omitempty"`
	note     string           // listing fetch state for the STATE text, e.g. a failed refresh cooling down
}

// modelLimits holds both observations of a model's token limits, each under its source; neither replaces the other.
type modelLimits struct {
	Listed  tokenLimits `json:"listed,omitzero"`  // what the provider's own listing reported for this login
	Catalog tokenLimits `json:"catalog,omitzero"` // the catalog fact; the proxy caps output tokens by this one
}

// tokenLimits is one observation; zero means that source said nothing.
type tokenLimits struct {
	ContextWindow int `json:"context_window,omitempty"`
	MaxOutput     int `json:"max_output,omitempty"`
}

// limitsOf pairs the listing's numbers with the catalog's; nil when neither source has one.
func limitsOf(listed reach.ServedModel, cat *models.Catalog, id route.ModelID) *modelLimits {
	meta, _ := cat.Lookup(id)
	l := modelLimits{
		Listed:  tokenLimits{ContextWindow: listed.ContextWindow, MaxOutput: listed.MaxOutput},
		Catalog: tokenLimits{ContextWindow: meta.ContextWindow, MaxOutput: meta.MaxOutput},
	}
	if l == (modelLimits{}) {
		return nil
	}
	return &l
}

type modelRows struct {
	Schema int        `json:"schema"`
	Rows   []modelRow `json:"rows"`
}

const gatewayModelsLine = "claude-code gateway models [--provider P] [--profile P] [--format text|json]"

func runGatewayModels(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "only this provider")
	profile := fs.String("profile", "", "only this profile")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(gatewayModelsLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "gateway models", pos, *format); code != -1 {
		return code
	}
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "gateway models", err)
	}
	reg, err := LoadProviderRegistry(store)
	cat, _ := LoadModelCatalog(store) // without a catalog the rows carry the listing's limits alone
	_ = store.Close()                 // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return verb.FailRuntime(streams, "gateway models", err)
	}
	doc := modelRows{Schema: modelRowsSchema, Rows: servedRows(reg, cat, route.ProviderID(*provider), route.ProfileID(*profile))}
	if *format == "json" {
		return verb.WriteJSONExit(streams, doc)
	}
	formatModelRows(streams.Out, doc.Rows)
	return verb.ExitOK
}

// servedRows reads each login's cached listing; a login with no listing has no rows, since nothing proves its models.
func servedRows(reg *registry.Registry, cat *models.Catalog, provider route.ProviderID, profile route.ProfileID) []modelRow {
	cache := dbxServedCache()
	now := time.Now().UTC()
	rows := []modelRow{}
	for _, spec := range reg.AllProviders() {
		if provider != "" && spec.ID != provider {
			continue
		}
		for _, prof := range reg.Accounts(spec.ID) {
			if profile != "" && prof.ID != profile {
				continue
			}
			entry, ok := cache.Entry(string(spec.ID.Login(prof.ID)))
			if !ok {
				continue
			}
			for _, m := range entry.Models {
				catalog := registry.CatalogModel(spec, m.ID)
				wire := m.Wire
				if spec.ID == route.ProviderDatabricks && wire != route.WireInvocations {
					wire = modelWire(spec, catalog, m.Wire, cat)
				}
				rows = append(rows, modelRow{
					Provider: spec.ID, Profile: prof.ID, Host: entry.Host, ModelID: catalog,
					Served: registry.ServedIn(spec, catalog, entry.Models), Wire: wire, Ready: m.Ready, State: m.State,
					Fresh: entry.Fresh(now), Task: m.Task, Limits: limitsOf(m, cat, catalog), note: listingNote(entry, now),
				})
			}
		}
	}
	slices.SortFunc(rows, func(a, b modelRow) int {
		return strings.Compare(string(a.Provider)+"\x00"+string(a.Profile)+"\x00"+string(a.ModelID),
			string(b.Provider)+"\x00"+string(b.Profile)+"\x00"+string(b.ModelID))
	})
	return rows
}

// listingNote names a failing listing refresh; the cached models stay served until a fetch succeeds.
func listingNote(entry inventory.ServedEntry, now time.Time) string {
	if entry.Failures == 0 {
		return ""
	}
	if !entry.CoolingDown(now) {
		return fmt.Sprintf("listing fetch failed %dx, retry due", entry.Failures)
	}
	return fmt.Sprintf("listing fetch failed %dx, retry in %s", entry.Failures, entry.RetryAt.Sub(now).Round(time.Second))
}

func formatModelRows(w io.Writer, rows []modelRow) {
	theme := ansi.ThemeFor(w)
	if len(rows) == 0 {
		fmt.Fprintln(w, theme.Dim("no served-model listing is cached; a route plan or `claude-code databricks check` fills it"))
		return
	}
	t := ansi.Table{Columns: []string{"PROVIDER", "PROFILE", "MODEL", "SERVED AS", "WIRE", "STATE"}, Theme: theme}
	for _, r := range rows {
		state := "ready"
		switch {
		case r.Task != "" && !strings.Contains(r.Task, "chat"):
			state = "not chat (" + r.Task + ")"
		case !r.Ready && r.State != "":
			state = r.State
		case !r.Ready:
			state = "not ready"
		}
		switch {
		case r.note != "":
			state += " (" + r.note + ")"
		case !r.Fresh:
			state += " (stale listing)"
		}
		t.Rows = append(t.Rows, []string{string(r.Provider), string(r.Profile), string(r.ModelID), string(r.Served), string(r.Wire), state})
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d rows", len(rows))))
}

// ChatWireEligible drops non-chat endpoints (such as Databricks invocations endpoints) from chat model discovery.
func ChatWireEligible(provider route.ProviderID, w route.Wire) bool {
	if provider != route.ProviderDatabricks {
		return true
	}
	switch w {
	case route.WireAnthropic, route.WireOpenAI, route.WireResponses, route.WireGemini:
		return true
	default:
		return false
	}
}

// filterModelsForAgent restricts Group 1 CLIs to their own model family while keeping Group 2 surfaces open.
func filterModelsForAgent(agent route.AgentID, runner route.Runner, ids []route.ModelID, cat *models.Catalog) []route.ModelID {
	want := singleFamilyOf(agent, runner)
	if want == "" {
		return ids
	}
	out := make([]route.ModelID, 0, len(ids))
	for _, id := range ids {
		if modelFamilyOf(id, cat) == want {
			out = append(out, id)
		}
	}
	return out
}

func stampLoginHost(
	logins map[route.LoginID]reach.LoginState, login route.LoginID, spec registry.ProviderSpec, prof registry.ProfileSpec,
) {
	host := cmp.Or(prof.WorkspaceHost, prof.BaseURL, spec.BaseURL)
	if host == "" {
		return
	}
	st, exists := logins[login]
	if !exists {
		st = reach.LoginState{Login: login, Provider: spec.ID, Profile: prof.ID, Auth: prof.Auth, Health: reach.HealthUnknown}
	}
	st.HostURL = host
	logins[login] = st
}

func summarizeSkips(skips []route.SkipReason) string {
	counts := map[string]int{}
	var order []string
	for _, s := range skips {
		g := cmp.Or(string(s.Gate), "other")
		if counts[g] == 0 {
			order = append(order, g)
		}
		counts[g]++
	}
	slices.Sort(order)
	parts := make([]string, 0, len(order))
	for _, g := range order {
		parts = append(parts, fmt.Sprintf("%s=%d", g, counts[g]))
	}
	return strings.Join(parts, ", ")
}

func modelFamilyOf(id route.ModelID, cat *models.Catalog) string {
	if cat != nil {
		if meta, ok := cat.Lookup(id); ok && meta.Family != "" {
			return strings.ToLower(meta.Family)
		}
	}
	s := strings.ToLower(string(id))
	switch {
	case strings.HasPrefix(s, "claude-"):
		return "claude"
	case strings.HasPrefix(s, "gemini-"):
		return "gemini"
	case strings.HasPrefix(s, "gpt-"), strings.HasPrefix(s, "o1"), strings.HasPrefix(s, "o3"), strings.HasPrefix(s, "o4"):
		return "gpt"
	default:
		return ""
	}
}

// singleFamilyOf returns the locked model family for Group 1 CLIs (claude, codex, gemini); empty means Group 2.
func singleFamilyOf(agent route.AgentID, runner route.Runner) string {
	if runner == route.RunnerPi {
		return ""
	}
	switch agent {
	case route.AgentClaude:
		return "claude"
	case route.AgentCodex:
		return "gpt"
	case route.AgentGemini:
		return "gemini"
	default:
		return ""
	}
}

// acquireGitHubToken opens the vault only for the token lookup/mint, releasing the lock before network I/O.
func acquireGitHubToken(
	ctx context.Context, vaultPath string, spec registry.ProviderSpec, prof registry.ProfileSpec,
) (auth.Token, error) {
	var store *vault.Store
	if s, err := OpenVaultStore(ctx, vaultPath); err == nil {
		store = s
		defer func() { _ = store.Close() }()
	}
	return auth.NewAcquirer(store, nil).Acquire(ctx, spec, prof)
}

// fetchGitHubServed lists one login's models under catalog ids, so served checks compare like with like.
func fetchGitHubServed(
	ctx context.Context, vaultPath string, spec registry.ProviderSpec, prof registry.ProfileSpec,
) ([]reach.ServedModel, error) {
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout)
	defer cancel()
	tok, err := acquireGitHubToken(ctx, vaultPath, spec, prof)
	if err != nil {
		return nil, err
	}
	if tok.Value == "" {
		return nil, errors.New("no token to list models with")
	}
	listed, err := inventory.FetchGitHubModels(ctx, nil, prof.BaseURL, tok.Value, spec.Headers)
	if err != nil {
		return nil, err
	}
	out := make([]reach.ServedModel, 0, len(listed))
	for _, m := range listed {
		// The listing's spelling is kept beside the catalog id: no rule turns "gpt-4o-2024-05-13" back correctly.
		m.Served, m.ID = m.ID, registry.CatalogModel(spec, m.ID)
		out = append(out, m)
	}
	return out, nil
}

// refreshGitHubServed re-lists each enabled github login whose cached listing is stale; a failure keeps the old one.
func refreshGitHubServed(
	ctx context.Context, vaultPath string, reg *registry.Registry, filter inventoryFilter,
	provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderGitHub)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	profiles := reg.Accounts(spec.ID)
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, githubListTimeout) // one bound for every login: a plan waits this long at most
	defer cancel()
	for _, prof := range profiles {
		login := string(prof.Login())
		entry, found := cache.Entry(login)
		if prof.Disabled || (found && entry.Fresh(now) && spelled(entry.Models)) || entry.CoolingDown(now) {
			continue
		}
		if ctx.Err() != nil {
			break // the bound is spent; the logins not reached are listed by a later plan
		}
		listed, err := fetchGitHubServed(ctx, vaultPath, spec, prof)
		if err != nil && caller.Err() == nil { // our own bound running out is this login's failure, a caller's cancel is not
			failed, _ := cache.PutFailure(login, prof.BaseURL, now)
			slog.Info("gateway: github model listing failed, cooling down", "login", login, "error", err,
				"failures", failed.Failures, "retry_at", failed.RetryAt)
		}
		if err != nil {
			continue
		}
		_ = cache.PutHost(login, prof.BaseURL, listed, now)
	}
}

const magnitudeListTimeout = 500 * time.Millisecond

// refreshMagnitudeServed queries local Magnitude /models on loopback (500ms cap, fail-open) and caches served IDs.
func refreshMagnitudeServed(
	ctx context.Context, reg *registry.Registry, filter inventoryFilter, provStateDir string, now time.Time,
) {
	spec, ok := reg.Provider(route.ProviderMagnitude)
	if !ok || spec.Disabled || !filter.reaches(spec.ID) {
		return
	}
	cache := inventory.NewServedCache(filepath.Join(provStateDir, "served-cache.json"), 0)
	for _, prof := range reg.Accounts(spec.ID) {
		if prof.Disabled {
			continue
		}
		login := string(prof.Login())
		if entry, found := cache.Entry(login); found && entry.Fresh(now) && spelled(entry.Models) {
			continue
		}
		base, err := registry.Endpoint(route.Resolved{Provider: spec.ID, Profile: prof.ID, Login: prof.Login(), Wire: route.WireOpenAI}, spec, prof)
		if err != nil {
			continue
		}
		listed, err := fetchMagnitudeModels(ctx, base)
		if err != nil || len(listed) == 0 {
			continue
		}
		_ = cache.PutHost(login, base, listed, now)
	}
}

func fetchMagnitudeModels(ctx context.Context, base string) ([]reach.ServedModel, error) {
	ctx, cancel := context.WithTimeout(ctx, magnitudeListTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpx.NewLoopbackClient(magnitudeListTimeout).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("magnitude models HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
			TopProvider   *struct {
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&doc); err != nil {
		return nil, err
	}
	out := make([]reach.ServedModel, 0, len(doc.Data))
	for _, item := range doc.Data {
		id, family := normalizeMagnitudeModel(item.ID)
		if !id.Valid() {
			continue
		}
		maxOut := 0
		if item.TopProvider != nil {
			maxOut = item.TopProvider.MaxCompletionTokens
		}
		out = append(out, reach.ServedModel{
			ID: id, Served: route.ModelID(item.ID), Family: family, Wire: route.WireOpenAI,
			ContextWindow: item.ContextLength, MaxOutput: maxOut, Reasoning: true, Ready: true,
		})
	}
	return out, nil
}

func normalizeMagnitudeModel(raw string) (route.ModelID, string) {
	low := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.Contains(low, "qwen3.8-27b"):
		return "qwen3-8-27b", "qwen"
	case strings.Contains(low, "gemma-4-12b"):
		return "gemma-4-12b", "gemma"
	case strings.Contains(low, "lfm3-1.7b"):
		return "lfm3-1-7b", "liquid"
	}
	part := low
	if idx := strings.LastIndex(part, "/"); idx >= 0 {
		part = part[idx+1:]
	}
	part = strings.TrimSuffix(part, ".gguf")
	part = strings.NewReplacer(":", "-", ".", "-", " ", "-").Replace(part)
	return route.ModelID(part), ""
}
