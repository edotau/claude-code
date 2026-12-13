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

// VSCodeGatewayVerifiedKey is the verified-set key of one workspace profile's AI Gateway model.
func VSCodeGatewayVerifiedKey(profile route.ProfileID, model route.ModelID) string {
	return string(profile) + "/system.ai." + string(model)
}

// VSCodeModels is the picker listing, one entry per workspace or Google account tab.
// Each Databricks workspace tab combines verified databricks-* serving models and verified system.ai.* gateway models.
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
		tabSurf := effectiveVSCodeSurface(ch)
		rows := buildVSCodeModelsForTab(ch, tabSurf, cat, logins[ch.Login], verified, now)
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
			if src, ok := registry.AIGatewaySourceProfile(c.Cell.Profile); ok {
				set[VSCodeGatewayVerifiedKey(src, c.Cell.Model)] = true
			}
		case c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway:
			set[VSCodeGatewayVerifiedKey(c.Cell.Profile, c.Cell.Model)] = true
			set[VSCodeVerifiedKey(registry.AIGatewayProfileID(c.Cell.Profile), c.Cell.Model)] = true
		}
	}
	return set, err
}

func buildVSCodeModelsForTab(
	ch dbx.ProfileCheck, tabSurf route.Surface, cat *models.Catalog,
	st reach.LoginState, verified map[string]bool, now time.Time,
) []vscodeModelRecord {
	isDBX := ch.Account.Provider == "" || ch.Account.Provider.IsDatabricksWorkspace()
	endpointScopedGW := ch.Surface == "" && ch.Account.Provider == route.ProviderDatabricks &&
		strings.Contains(strings.ToLower(ch.Host), "/ai-gateway")
	// Virtual ultra-rotate-* rows are backed by verified HTTP pools, not reach.db rows named "ultra-rotate".
	ultra := isUltraRotateCheck(ch)
	var out []vscodeModelRecord
	seen := map[string]bool{}
	for _, m := range ch.Models {
		modelSurf := modelSurface(m, tabSurf)
		rows := buildVSCodeModelsForSurface(modelSurf, []reach.ServedModel{m}, cat, st, now)
		for _, r := range rows {
			if seen[r.ModelID] {
				continue
			}
			if !ultra && isDBX && !endpointScopedGW && !isVSCodeModelVerified(ch.Profile, modelSurf, r.ModelID, verified) {
				continue
			}
			seen[r.ModelID] = true
			badge := vscodeModelBadge(ch.Account.Provider, modelSurf)
			if ultra {
				badge = ultraRotateBadge
			}
			r.Name = r.Name + " (" + badge + ")"
			out = append(out, r)
		}
	}
	return out
}

const ultraRotateBadge = "Auto Rotate"

func isUltraRotateCheck(ch dbx.ProfileCheck) bool {
	return strings.TrimSpace(string(ch.Profile)) == UltraRotateProfile
}

func modelSurface(m reach.ServedModel, fallback route.Surface) route.Surface {
	if strings.HasPrefix(string(m.ID), "system.ai.") || strings.HasPrefix(string(m.Served), "system.ai.") {
		return route.SurfaceGateway
	}
	if strings.HasPrefix(string(m.ID), "databricks-") || strings.HasPrefix(string(m.Served), "databricks-") {
		return route.SurfaceServing
	}
	return fallback
}

func isVSCodeModelVerified(profile route.ProfileID, surf route.Surface, modelID string, verified map[string]bool) bool {
	plain := route.ModelID(strings.TrimPrefix(strings.TrimPrefix(modelID, "databricks-"), "system.ai."))
	if surf == route.SurfaceGateway {
		if verified[VSCodeGatewayVerifiedKey(profile, plain)] ||
			verified[VSCodeVerifiedKey(registry.AIGatewayProfileID(profile), plain)] {
			return true
		}
		if src, ok := registry.AIGatewaySourceProfile(profile); ok {
			return verified[VSCodeGatewayVerifiedKey(src, plain)] || verified[VSCodeVerifiedKey(profile, plain)]
		}
		return false
	}
	return verified[VSCodeVerifiedKey(profile, plain)]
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

func vscodeModelBadge(p route.ProviderID, surf route.Surface) string {
	if p == route.ProviderGoogle {
		return "google"
	}
	if p == "" || p.IsDatabricksWorkspace() {
		if surf == route.SurfaceGateway || p == route.ProviderAIGateway {
			return "◆ AI Gateway"
		}
		return "◆ DBX"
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

// VSCodeTabChecks keeps one unified tab per workspace host (serving + AI Gateway models) plus Google tabs.
// An ultra-rotate check is always kept, first and unmerged, so the Auto tab leads the picker.
func VSCodeTabChecks(checks []dbx.ProfileCheck, cat *models.Catalog) []dbx.ProfileCheck {
	out := make([]dbx.ProfileCheck, 0, len(checks))
	for _, ch := range checks {
		if isUltraRotateCheck(ch) {
			out = append(out, ch)
			break
		}
	}
	at := map[string]int{}
	for _, ch := range checks {
		if isUltraRotateCheck(ch) {
			continue
		}
		surf := effectiveVSCodeSurface(ch)
		if !hasEligibleVSCodeModel(ch, surf, cat) {
			continue
		}
		key := vscodeTabKey(ch)
		i, seen := at[key]
		if !seen || key == "" {
			at[key] = len(out)
			out = append(out, ch)
			continue
		}
		out[i] = mergeVSCodeTabCheck(out[i], ch)
	}
	return out
}

func hasEligibleVSCodeModel(ch dbx.ProfileCheck, fallback route.Surface, cat *models.Catalog) bool {
	for _, m := range ch.Models {
		surf := modelSurface(m, fallback)
		if len(buildVSCodeModelsForSurface(surf, []reach.ServedModel{m}, cat, reach.LoginState{}, time.Time{})) > 0 {
			return true
		}
	}
	return false
}

func mergeVSCodeTabCheck(cur, next dbx.ProfileCheck) dbx.ProfileCheck {
	lead, extra := cur, next
	if betterVSCodeTab(cur, next) {
		lead, extra = next, cur
	}
	merged := make([]reach.ServedModel, 0, len(lead.Models)+len(extra.Models))
	seen := make(map[route.ModelID]bool, len(lead.Models)+len(extra.Models))
	for _, list := range [][]reach.ServedModel{lead.Models, extra.Models} {
		for _, m := range list {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			merged = append(merged, m)
		}
	}
	lead.Models = merged
	return lead
}

func effectiveVSCodeSurface(ch dbx.ProfileCheck) route.Surface {
	if ch.Surface == route.SurfaceGateway || ch.Account.Provider == route.ProviderAIGateway ||
		strings.Contains(strings.ToLower(ch.Host), "/ai-gateway") {
		return route.SurfaceGateway
	}
	return cmp.Or(ch.Surface, route.SurfaceServing)
}

// betterVSCodeTab prefers canonical workspace tabs over gw-* mirrors, then healthy own-auth, then user OAuth over M2M.
func betterVSCodeTab(cur, next dbx.ProfileCheck) bool {
	curWorkspace := !isMirroredGatewayTab(cur)
	nextWorkspace := !isMirroredGatewayTab(next)
	if curWorkspace != nextWorkspace {
		return nextWorkspace
	}
	curOK, nextOK := isOwnAuthHealthy(cur), isOwnAuthHealthy(next)
	if curOK != nextOK {
		return nextOK
	}
	return string(cur.Account.Auth.Kind) == "m2m" && string(next.Account.Auth.Kind) != "m2m"
}

func isMirroredGatewayTab(ch dbx.ProfileCheck) bool {
	return ch.Account.Provider == route.ProviderAIGateway ||
		strings.HasPrefix(string(ch.Profile), registry.AIGatewayProfilePrefix)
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
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(ch.Host)), "/")
	host = strings.TrimSuffix(host, "/ai-gateway")
	if host == "" {
		prof := ch.Profile
		if src, ok := registry.AIGatewaySourceProfile(prof); ok {
			prof = src
		}
		return "dbx:" + string(prof)
	}
	return "dbx:" + host
}
