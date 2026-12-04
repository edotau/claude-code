package cli

import (
	"context"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

type vscodeModelsResponse struct {
	Profiles []vscodeProfileModels `json:"profiles"`
}

type vscodeProfileModels struct {
	Profile string              `json:"profile"`
	Host    string              `json:"host"`
	Base    string              `json:"base"`
	Models  []vscodeModelRecord `json:"models"`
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

func runConfigureVSCodeModels(ctx context.Context, streams IO) int {
	env, err := openDbxEnv(ctx, "", false)
	if err != nil {
		return failRuntime(streams, "configure vscode --models", err)
	}
	defer env.close()
	report, err := buildDatabricksReport(ctx, env, false)
	if err != nil {
		return failRuntime(streams, "configure vscode --models", err)
	}
	addr := resolveVSCodeProxyAddr(ctx)
	cat, _ := models.LoadJSON(assets.RoutingDefaults())
	out := vscodeModelsResponse{Profiles: make([]vscodeProfileModels, 0, len(report.Checks))}
	for _, ch := range report.Checks {
		rows := buildVSCodeProfileModels(ch.Models, cat)
		if len(rows) == 0 {
			continue
		}
		prof := string(ch.Profile)
		out.Profiles = append(out.Profiles, vscodeProfileModels{
			Profile: prof,
			Host:    ch.Host,
			Base:    "http://" + addr + "/p/" + prof,
			Models:  rows,
		})
	}
	return writeJSONExit(streams, out)
}

func resolveVSCodeProxyAddr(ctx context.Context) string {
	life := &daemon.Lifecycle{StateDir: paths.StateDir()}
	if st, err := life.Status(ctx); err == nil && st.Health != nil && st.Health.Addr != "" {
		return st.Health.Addr
	}
	return defaultProxyAddr
}

func buildVSCodeProfileModels(served []reach.ServedModel, cat *models.Catalog) []vscodeModelRecord {
	var rows []vscodeModelRecord
	for _, m := range served {
		if !m.Ready {
			continue
		}
		wire := string(m.Wire)
		wirePath := vscodeWirePath(wire)
		if wirePath == "" {
			continue
		}
		id := string(m.ID)
		plain := strings.TrimPrefix(id, "databricks-")
		rec := vscodeModelRecord{
			ModelID: id, Name: plain, Wire: wire, Path: wirePath, ToolCalling: true,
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

func vscodeWirePath(wire string) string {
	switch strings.ToLower(strings.TrimSpace(wire)) {
	case "anthropic":
		return "/v1/messages"
	case "openai":
		return "/v1/chat/completions"
	case "responses":
		return "/v1/responses"
	default:
		return ""
	}
}
