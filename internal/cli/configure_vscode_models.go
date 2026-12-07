package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/ops/vscode"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

type vscodeModelsResponse struct {
	Profiles []vscodeProfileModels `json:"profiles"`
}

type vscodeProfileModels struct {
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
	cat, _ := loadModelCatalog(env.store)
	out := vscodeModelsResponse{Profiles: make([]vscodeProfileModels, 0, len(report.Checks))}
	for _, ch := range vscodeTabChecks(report.Checks, cat) {
		rows := buildVSCodeProfileModels(ch.Models, cat)
		prof := string(ch.Profile)
		out.Profiles = append(out.Profiles, vscodeProfileModels{
			Account: ch.Account,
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
	if st, err := life.Status(ctx); err == nil && st.Healthy && st.Health != nil && st.Health.Addr != "" {
		return st.Health.Addr
	}
	return defaultProxyAddr
}

func buildVSCodeProfileModels(served []reach.ServedModel, cat *models.Catalog) []vscodeModelRecord {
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

func stageVSCodeDatabricksExtension(ctx context.Context) (*vscode.ExtensionResult, error) {
	srcDir := filepath.Join(paths.ConfigDir(), "vscode", "databricks-models")
	if _, err := os.Stat(filepath.Join(srcDir, "package.json")); err != nil {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	profiles := readyDatabricksVSCodeProfiles(ctx)
	stageDir := filepath.Join(paths.StateDir(), "harness", "vscode", "databricks-models")
	res, err := vscode.StageExtension(srcDir, stageDir, profiles)
	if err != nil {
		return nil, err
	}
	linked, err := vscode.LinkExtension(home, stageDir, res.ID)
	if err != nil {
		return &res, err
	}
	res.Linked = linked
	// Also keep vscode/agents-view linked when present in the checkout.
	agentsSrc := filepath.Join(paths.ConfigDir(), "vscode", "agents-view")
	if _, statErr := os.Stat(filepath.Join(agentsSrc, "package.json")); statErr == nil {
		if agentsRes, linkErr := vscode.LinkSourceExtension(home, agentsSrc); linkErr == nil {
			res.Linked = append(res.Linked, agentsRes.Linked...)
		}
	}
	return &res, nil
}

func readyDatabricksVSCodeProfiles(ctx context.Context) []string {
	env, err := openDbxEnv(ctx, "", false)
	if err != nil {
		return nil
	}
	defer env.close()
	report, err := buildDatabricksReport(ctx, env, false)
	if err != nil {
		return nil
	}
	cat, _ := loadModelCatalog(env.store)
	var out []string
	for _, ch := range vscodeTabChecks(report.Checks, cat) {
		out = append(out, string(ch.Profile))
	}
	return out
}

// vscodeTabChecks keeps one profile per workspace host for the Copilot picker, so each workspace is one tab: of the
// profiles that serve models there, the owner's own login wins over the service principal paired with it.
func vscodeTabChecks(checks []dbx.ProfileCheck, cat *models.Catalog) []dbx.ProfileCheck {
	out := make([]dbx.ProfileCheck, 0, len(checks))
	at := map[string]int{}
	for _, ch := range checks {
		if len(buildVSCodeProfileModels(ch.Models, cat)) == 0 {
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
