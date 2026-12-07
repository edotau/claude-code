package configure

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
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

func BuildVSCodeProfileModels(served []reach.ServedModel, cat *models.Catalog) []vscodeModelRecord {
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
		if len(BuildVSCodeProfileModels(ch.Models, cat)) == 0 {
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
