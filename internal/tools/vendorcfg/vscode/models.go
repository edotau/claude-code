package vscode

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

type VSCodeModelsResponse struct {
	Profiles []VSCodeProfileModels `json:"profiles"`
}

type VSCodeProfileModels struct {
	Account reach.AccountBinding `json:"account"`
	Profile string               `json:"profile"`
	Host    string               `json:"host"`
	Base    string               `json:"base"`
	Models  []vscodeModelRecord  `json:"models"`
}

type vscodeModelRecord struct {
	ModelID         string `json:"model_id"`
	Name            string `json:"name"`
	Wire            string `json:"wire"`
	Path            string `json:"path"`
	ContextWindow   int    `json:"contextWindow,omitempty"`
	MaxOutputTokens int    `json:"maxOutputTokens,omitempty"`
	ToolCalling     bool   `json:"toolCalling"`
	Vision          bool   `json:"vision"`
}

// VSCodeVerifiedKey is the verified-set key of one serving profile and plain model id.
func VSCodeVerifiedKey(profile route.ProfileID, model route.ModelID) string {
	return string(profile) + "/" + string(model)
}

// VSCodeModels is the picker listing, one entry per tab; loginStatePath names the file of observed model holds.
// A serving profile keeps only the models whose VSCodeVerifiedKey is in verified; the gateway entry is unfiltered.
func VSCodeModels(
	checks []dbx.ProfileCheck, cat *models.Catalog, verified map[string]bool, loginStatePath, proxyAddr string,
	now time.Time,
) VSCodeModelsResponse {
	// A missing or unreadable state file hides nothing: the listing stays what the workspace serves.
	logins, _ := inventory.NewStateStore(loginStatePath).Load()
	tabs := VSCodeTabChecks(checks, cat)
	out := VSCodeModelsResponse{Profiles: make([]VSCodeProfileModels, 0, len(tabs))}
	for _, ch := range tabs {
		prof := string(ch.Profile)
		surf := effectiveVSCodeSurface(ch)
		rows := buildVSCodeModelsForSurface(surf, ch.Models, cat, logins[ch.Login], now)
		if ch.Account.Provider == "" || ch.Account.Provider.IsDatabricksWorkspace() {
			if ch.Account.Provider == route.ProviderAIGateway || surf != route.SurfaceGateway {
				rows = onlyVerified(rows, ch.Profile, verified)
			}
		}
		tag := vscodeEndpointTag(ch.Account.Provider)
		for i := range rows {
			rows[i].Name = rows[i].Name + " (" + tag + ")"
		}
		out.Profiles = append(out.Profiles, VSCodeProfileModels{
			Account: ch.Account,
			Profile: prof,
			Host:    ch.Host,
			Base:    "http://" + proxyAddr + "/p/" + prof,
			Models:  rows,
		})
	}
	return out
}

// LoadVSCodeVerified keys ok serving and AI Gateway rows of reach.db; a missing store yields an empty set.
func LoadVSCodeVerified(ctx context.Context, path string) (map[string]bool, error) {
	set := map[string]bool{}
	db, err := reachdb.OpenReadOnly(ctx, path)
	if err != nil {
		return set, err
	}
	defer func() { _ = db.Close() }()
	checks, err := db.Verified(ctx)
	for _, c := range checks {
		switch {
		case c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupServing:
			set[VSCodeVerifiedKey(c.Cell.Profile, c.Cell.Model)] = true
		case c.Cell.Provider == route.ProviderAIGateway:
			set[VSCodeVerifiedKey(c.Cell.Profile, c.Cell.Model)] = true
		case c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway:
			set[VSCodeVerifiedKey(registry.AIGatewayProfileID(c.Cell.Profile), c.Cell.Model)] = true
		}
	}
	return set, err
}

// onlyVerified drops rows the reach store has no ok serving row for, since the proxy refuses them.
func onlyVerified(rows []vscodeModelRecord, profile route.ProfileID, verified map[string]bool) []vscodeModelRecord {
	kept := make([]vscodeModelRecord, 0, len(rows))
	for _, r := range rows {
		plain := strings.TrimPrefix(strings.TrimPrefix(r.ModelID, "databricks-"), "system.ai.")
		if verified[VSCodeVerifiedKey(profile, route.ModelID(plain))] {
			kept = append(kept, r)
		}
	}
	return kept
}

// BuildVSCodeProfileModels lists one profile's picker rows; a model st holds as deprecated at now is left out.
func BuildVSCodeProfileModels(
	served []reach.ServedModel, cat *models.Catalog, st reach.LoginState, now time.Time,
) []vscodeModelRecord {
	return buildVSCodeModelsForSurface(route.SurfaceServing, served, cat, st, now)
}

func buildVSCodeModelsForSurface(
	surface route.Surface, served []reach.ServedModel, cat *models.Catalog, st reach.LoginState, now time.Time,
) []vscodeModelRecord {
	var rows []vscodeModelRecord
	for _, m := range served {
		if !m.Ready || !m.Chat() { // a non-chat endpoint cannot answer a picker request
			continue
		}
		clientWire := m.Wire
		if clientWire == route.WireGemini {
			// VS Code speaks anthropic/openai/responses to the loopback proxy, which translates onto gemini/v1beta.
			clientWire = route.WireAnthropic
		}
		wirePath := vscodeWirePath(clientWire)
		if wirePath == "" {
			continue
		}
		id := string(m.ID)
		plain := strings.TrimPrefix(strings.TrimPrefix(id, "databricks-"), "system.ai.")
		if inventory.IsModelDeprecated(st, route.ModelID(plain), now) {
			continue
		}
		family := inferModelFamily(m.Family, plain, cat)
		if surface == route.SurfaceGateway && family != "gemini" {
			continue // AI Gateway endpoints expose only Gemini models
		}
		rec := vscodeModelRecord{
			ModelID: id, Name: id, Wire: string(clientWire), Path: wirePath, ToolCalling: true,
			Vision: isVisionFamily(family),
		}
		if cat != nil {
			if meta, ok := cat.Lookup(route.ModelID(plain)); ok {
				rec.ContextWindow = meta.ContextWindow
				rec.MaxOutputTokens = meta.MaxOutput
			}
		}
		rows = append(rows, rec)
	}
	return rows
}

func inferModelFamily(listed, plain string, cat *models.Catalog) string {
	if s := strings.TrimSpace(listed); s != "" {
		return s
	}
	if cat != nil {
		if meta, ok := cat.Lookup(route.ModelID(plain)); ok && meta.Family != "" {
			return meta.Family
		}
	}
	low := strings.ToLower(plain)
	switch {
	case strings.HasPrefix(low, "gemini-"):
		return "gemini"
	case strings.HasPrefix(low, "claude-"):
		return "claude"
	case strings.HasPrefix(low, "gpt-"):
		return "gpt"
	default:
		return ""
	}
}

func isVisionFamily(family string) bool {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "claude", "gpt", "gemini":
		return true
	default:
		return false
	}
}

func vscodeEndpointTag(p route.ProviderID) string {
	if p == route.ProviderGoogle {
		return "google"
	}
	if p == "" || p.IsDatabricksWorkspace() {
		return "databricks"
	}
	return string(p)
}

func vscodeWirePath(wire route.Wire) string {
	switch wire {
	case route.WireAnthropic:
		return "/v1/messages"
	case route.WireOpenAI:
		return "/v1/chat/completions"
	case route.WireResponses:
		return "/v1/responses"
	default:
		return ""
	}
}

// VSCodeTabChecks keeps one profile per workspace host for the Copilot picker, so each workspace is one tab: of the
// profiles that serve models there, the owner's own login wins over the service principal paired with it.
func VSCodeTabChecks(checks []dbx.ProfileCheck, cat *models.Catalog) []dbx.ProfileCheck {
	out := make([]dbx.ProfileCheck, 0, len(checks))
	at := map[string]int{}
	for _, ch := range checks {
		surf := effectiveVSCodeSurface(ch)
		if len(buildVSCodeModelsForSurface(surf, ch.Models, cat, reach.LoginState{}, time.Time{})) == 0 {
			continue
		}
		key := vscodeTabKey(ch)
		i, seen := at[key]
		switch {
		case !seen || key == "":
			at[key] = len(out)
			out = append(out, ch)
		case betterVSCodeTab(out[i], ch):
			out[i] = ch
		}
	}
	return out
}

func effectiveVSCodeSurface(ch dbx.ProfileCheck) route.Surface {
	if ch.Surface == route.SurfaceGateway || ch.Account.Provider == route.ProviderAIGateway ||
		strings.Contains(strings.ToLower(ch.Host), "/ai-gateway") {
		return route.SurfaceGateway
	}
	return cmp.Or(ch.Surface, route.SurfaceServing)
}

// betterVSCodeTab prefers accounts whose own declared auth is healthy before preferring user OAuth over M2M.
func betterVSCodeTab(cur, next dbx.ProfileCheck) bool {
	curOK, nextOK := isOwnAuthHealthy(cur), isOwnAuthHealthy(next)
	if curOK != nextOK {
		return nextOK
	}
	return string(cur.Account.Auth.Kind) == "m2m" && string(next.Account.Auth.Kind) != "m2m"
}

func isOwnAuthHealthy(ch dbx.ProfileCheck) bool {
	if ch.Health != "" && ch.Health != reach.HealthOK {
		return false
	}
	if ch.Account.Auth.Health != "" && ch.Account.Auth.Health != reach.HealthOK {
		return false
	}
	if ch.Account.Auth.Kind == reach.AuthOAuth && ch.Account.Auth.Identity == "sp" {
		return false // user OAuth failed and fell back to service-principal minting
	}
	return true
}

func vscodeTabKey(ch dbx.ProfileCheck) string {
	if ch.Account.Provider == route.ProviderGoogle {
		return "google:" + string(ch.Profile)
	}
	host := strings.TrimRight(strings.ToLower(ch.Host), "/")
	surf := effectiveVSCodeSurface(ch)
	if host == "" {
		return string(surf) + ":" + string(ch.Profile)
	}
	return string(surf) + ":" + host
}
