package vscode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	endpoints "github.com/edotau/claude-code/internal/routing/served"
)

// maxOutputCap is the output cap current Claude/GPT tiers accept.
const maxOutputCap = 32_000

// wirePath maps a router wire to the path the proxy serves it on, appended to the /p/<profile> session base.
var wirePath = map[string]string{
	providers.ProtocolAnthropic: endpoints.ClientPath(providers.ProtocolAnthropic, "", false),
	providers.ProtocolOpenAI:    "/" + providers.ProtocolOpenAI + endpoints.ClientPath(providers.ProtocolOpenAI, "", false),
	providers.ProtocolResponses: "/" + providers.ProtocolResponses + endpoints.ClientPath(providers.ProtocolResponses, "", false),
}

// modelEntry is one chat model in the --models JSON, embedding the unified typed ModelEntry.
type modelEntry struct {
	catalog.ModelEntry
	Path              string `json:"path"`
	ContextWindow     int    `json:"contextWindow"`
	MaxOutputTokens   int    `json:"maxOutputTokens"`
	ToolCalling       bool   `json:"toolCalling"`
	Vision            bool   `json:"vision"`
	StatefulResponses *bool  `json:"statefulResponses,omitempty"`
}

// profileEntry is one signed-in profile's models behind its proxy session base.
type profileEntry struct {
	Profile string       `json:"profile"`
	Host    string       `json:"host"`
	Base    string       `json:"base"`
	Models  []modelEntry `json:"models"`
}

// routerBase is a seam for tests: the running proxy probe.
var routerBase = runningRouterBase

// runningRouterBase is the running proxy's base (its port may have moved), else the default port.
func runningRouterBase(ctx context.Context) string {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	port := proxy.DefaultPort
	if st, ok := proxy.Running(probe); ok {
		port = st.Port
	}
	return proxy.ViaBaseContext(ctx, proxy.Base(port))
}

// buildProfiles lists every signed-in Databricks serving profile's cached READY chat endpoints, no network.
func buildProfiles(ctx context.Context) ([]profileEntry, error) {
	reg, err := providers.Load()
	if err != nil {
		return nil, err
	}
	names := servingProfiles(reg)
	entries, cold := catalog.Inventory(ctx, reg, catalog.Query{Profiles: names, Source: catalog.SourceSnapshot})
	coldSet := map[string]bool{}
	for _, c := range cold {
		coldSet[c.Profile] = true
		fmt.Fprintf(os.Stderr, "claude-code: vscode models: %s has no cached listing, profile skipped "+
			"(claude-code models preflight --discover %s)\n", c.Profile, c.Profile)
	}
	byProfile := map[string][]catalog.ModelEntry{}
	for _, e := range entries {
		byProfile[e.Profile] = append(byProfile[e.Profile], e)
	}
	out := []profileEntry{}
	base := ""
	for _, name := range names {
		if coldSet[name] {
			continue
		}
		p := reg.Providers[name]
		if base == "" {
			base = routerBase(ctx)
		}
		out = append(out, profileEntry{
			Profile: name, Host: p.EndpointHost(), Base: proxy.SessionBase(base, name),
			Models: profileModels(p, byProfile[name]),
		})
	}
	return out, nil
}

// servingProfiles is every signed-in Databricks serving profile in registry order; it reads no listing.
func servingProfiles(reg *providers.Registry) []string {
	var out []string
	for _, name := range reg.ProfilesOf(providers.GroupDatabricks) {
		p := reg.Providers[name]
		if reg.ServingRow(name) == nil && p.Auth.Login == "" && providers.CredentialPresent(p) {
			out = append(out, name)
		}
	}
	return out
}

// profileModels maps p's inventory entries using the unified picker filter (READY chat, not dropped, not probe-failed).
func profileModels(p *providers.Provider, entries []catalog.ModelEntry) []modelEntry {
	out := []modelEntry{}
	for _, e := range entries {
		if e.PickerOK() && wirePath[e.Wire] != "" {
			out = append(out, modelFor(p, e))
		}
	}
	if len(out) == 0 && len(entries) > 0 {
		fmt.Fprintf(os.Stderr, "claude-code: vscode models: %s has no usable chat models yet "+
			"(claude-code opencode catalog check --all --profile %s)\n", p.Name, p.Name)
	}
	return out
}

// modelFor is one model: the unified entry plus editor limits, wire path, and capabilities.
func modelFor(p *providers.Provider, e catalog.ModelEntry) modelEntry {
	output := maxOutputCap
	if l, ok := models.Limits(e.ModelID); ok && l.Output > 0 {
		output = min(output, l.Output)
	}
	e.Name = e.ModelID
	m := modelEntry{
		ModelEntry:      e,
		Path:            wirePath[e.Wire],
		ContextWindow:   providers.Window(p, e.ModelID),
		MaxOutputTokens: output,
		ToolCalling:     true,
		Vision:          models.FamilyKind(e.ModelID) == models.FamilyClaude || strings.Contains(e.Capabilities, "vision"),
	}
	if e.Wire == providers.ProtocolResponses {
		stateless := false // Databricks keeps no prior responses: send full history every turn
		m.StatefulResponses = &stateless
	}
	return m
}

// probeTimeout is the per-request probe timeout, the `catalog check` default.
const probeTimeout = 30 * time.Second

// checkUsable is a seam for tests: the live endpoint probe.
var checkUsable = catalog.CheckUsable

// probeUnchecked probes profiles with no current-schema check cache, else a schema bump empties the picker.
func probeUnchecked(ctx context.Context) {
	reg, err := providers.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude-code: vscode probe: %v\n", err)
		return
	}
	for _, name := range servingProfiles(reg) {
		p := reg.Providers[name]
		if _, ok := catalog.LoadCheckCacheFor(p.Name, p.EndpointHost()); ok {
			continue
		}
		snap, ok := serving.RecallCtx(ctx, p)
		if !ok {
			continue // buildProfiles already names the discover command for this profile
		}
		results, cacheErr, err := checkUsable(p, snap.Models, nil, nil, true, probeTimeout)
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "claude-code: vscode probe %s: %v\n", name, err)
		case cacheErr != nil:
			fmt.Fprintf(os.Stderr, "claude-code: vscode probe %s: cache not written: %v\n", name, cacheErr)
		default:
			passed := 0
			for _, r := range results {
				if r.Status == serving.StatusOK {
					passed++
				}
			}
			fmt.Printf("claude-code: vscode probed %s: %d/%d models passed\n", name, passed, len(results))
		}
	}
}

// printModels writes the Databricks chat models as JSON for the editor's chat provider; it never writes a file.
func printModels(w io.Writer) error {
	profiles, err := buildProfiles(context.Background())
	if err != nil {
		return fmt.Errorf("models: %w", err)
	}
	return json.NewEncoder(w).Encode(struct {
		Profiles []profileEntry `json:"profiles"`
	}{profiles})
}
