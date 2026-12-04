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

// modelEntry is one chat model in the --models JSON.
type modelEntry struct {
	Provider          string `json:"provider"`
	Profile           string `json:"profile"`
	Auth              string `json:"auth"`
	ID                string `json:"id"`
	Name              string `json:"name"`
	Wire              string `json:"wire"`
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
	out := []profileEntry{}
	base := ""
	for _, name := range servingProfiles(reg) {
		p := reg.Providers[name]
		snap, ok := serving.RecallCtx(ctx, p)
		if !ok {
			fmt.Fprintf(os.Stderr, "claude-code: vscode models: %s has no cached listing, profile skipped "+
				"(claude-code models preflight --discover %s)\n", name, name)
			continue
		}
		if base == "" {
			base = routerBase(ctx)
		}
		out = append(out, profileEntry{Profile: name, Base: proxy.SessionBase(base, name), Models: profileModels(p, snap.Models)})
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

// validIDs is the MenuID set whose last saved probe on p passed, minus picker drops; unprobed ids are not valid.
func validIDs(p *providers.Provider) map[string]bool {
	dropped, _ := catalog.PickerDropped(p)
	hidden := providers.MenuIDSet(dropped)
	checks, _ := catalog.LoadCheckCache(p.Name)
	out := map[string]bool{}
	for id, r := range checks {
		if m := providers.MenuID(id); r.Status == serving.StatusOK && !hidden[m] {
			out[m] = true
		}
	}
	return out
}

// profileModels maps p's READY chat endpoints to entries, keeping only routable ids whose saved probe passed.
func profileModels(p *providers.Provider, infos []providers.ModelInfo) []modelEntry {
	out := []modelEntry{}
	valid := validIDs(p)
	for _, info := range infos {
		if !info.ReadyChat() || !valid[providers.MenuID(info.ID)] {
			continue
		}
		if wire, ok, _ := providers.WireFor(p, info.ID); ok {
			out = append(out, modelFor(p, info, wire))
		}
	}
	if len(out) == 0 && len(infos) > 0 {
		fmt.Fprintf(os.Stderr, "claude-code: vscode models: %s has no passing probe yet "+
			"(claude-code opencode catalog check --all --profile %s)\n", p.Name, p.Name)
	}
	return out
}

// modelFor is one model: the full endpoint name as id and label, with the wire and path that serve it.
func modelFor(p *providers.Provider, info providers.ModelInfo, wire string) modelEntry {
	output := maxOutputCap
	if l, ok := models.Limits(info.ID); ok && l.Output > 0 {
		output = min(output, l.Output)
	}
	m := modelEntry{Provider: p.Provider, Profile: p.Name, Auth: p.Auth.Method(), ID: info.ID, Name: info.ID, Wire: wire, Path: wirePath[wire], ContextWindow: providers.Window(p, info.ID),
		MaxOutputTokens: output, ToolCalling: true,
		Vision: models.FamilyKind(info.ID) == models.FamilyClaude || strings.Contains(info.Capabilities, "vision")}
	if wire == providers.ProtocolResponses {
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
		if _, ok := catalog.LoadCheckCache(p.Name); ok {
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
