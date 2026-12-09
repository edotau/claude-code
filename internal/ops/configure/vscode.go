package configure

import (
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/routing/models"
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

// VSCodeModels is the picker listing, one entry per tab; loginStatePath names the file of observed model holds.
func VSCodeModels(
	checks []dbx.ProfileCheck, cat *models.Catalog, loginStatePath, proxyAddr string, now time.Time,
) VSCodeModelsResponse {
	// A missing or unreadable state file hides nothing: the listing stays what the workspace serves.
	logins, _ := inventory.NewStateStore(loginStatePath).Load()
	tabs := VSCodeTabChecks(checks, cat)
	out := VSCodeModelsResponse{Profiles: make([]VSCodeProfileModels, 0, len(tabs))}
	for _, ch := range tabs {
		prof := string(ch.Profile)
		out.Profiles = append(out.Profiles, VSCodeProfileModels{
			Account: ch.Account,
			Profile: prof,
			Host:    ch.Host,
			Base:    "http://" + proxyAddr + "/p/" + prof,
			Models:  BuildVSCodeProfileModels(ch.Models, cat, logins[ch.Login], now),
		})
	}
	return out
}

// BuildVSCodeProfileModels lists one profile's picker rows; a model st holds as deprecated at now is left out.
func BuildVSCodeProfileModels(
	served []reach.ServedModel, cat *models.Catalog, st reach.LoginState, now time.Time,
) []vscodeModelRecord {
	var rows []vscodeModelRecord
	for _, m := range served {
		if !m.Ready || !m.Chat() { // a non-chat endpoint cannot answer a picker request
			continue
		}
		wirePath := vscodeWirePath(m.Wire)
		if wirePath == "" {
			continue
		}
		id := string(m.ID)
		plain := strings.TrimPrefix(id, "databricks-")
		if inventory.IsModelDeprecated(st, route.ModelID(plain), now) {
			continue
		}
		rec := vscodeModelRecord{
			ModelID: id, Name: id, Wire: string(m.Wire), Path: wirePath, ToolCalling: true,
			Vision: isVisionFamily(m.Family),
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

func isVisionFamily(family string) bool {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "claude", "gpt", "gemini":
		return true
	default:
		return false
	}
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
		if len(BuildVSCodeProfileModels(ch.Models, cat, reach.LoginState{}, time.Time{})) == 0 {
			continue
		}
		host := strings.TrimRight(strings.ToLower(ch.Host), "/")
		i, seen := at[host]
		switch {
		case !seen || host == "":
			at[host] = len(out)
			out = append(out, ch)
		case string(out[i].Account.Auth.Kind) == "m2m" && string(ch.Account.Auth.Kind) != "m2m":
			out[i] = ch
		}
	}
	return out
}
