package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
)

func stampLoginHost(
	logins map[route.LoginID]reach.LoginState, login route.LoginID, spec registry.ProviderSpec, prof registry.ProfileSpec,
) {
	host := firstNonEmpty(prof.WorkspaceHost, prof.BaseURL, spec.BaseURL)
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

// chatWireEligible drops non-chat endpoints (such as Databricks invocations endpoints) from chat model discovery.
func chatWireEligible(provider route.ProviderID, w route.Wire) bool {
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

func summarizeSkips(skips []route.SkipReason) string {
	counts := map[string]int{}
	var order []string
	for _, s := range skips {
		g := firstNonEmpty(string(s.Gate), "other")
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

type modelDiscoveryCheckReport struct {
	Accounts []databricksAccountSummary `json:"accounts"`
	Group1   []agentModelGroupSummary   `json:"group1"`
	Group2   []agentModelGroupSummary   `json:"group2"`
}

type databricksAccountSummary struct {
	Account     reach.AccountBinding `json:"account"`
	ReadyModels int                  `json:"ready_models"`
}

type agentModelGroupSummary struct {
	Target           string   `json:"target"`
	Group            string   `json:"group"`
	PreferredProfile string   `json:"preferred_profile,omitempty"`
	DatabricksModels int      `json:"databricks_models"`
	NativeModels     int      `json:"native_models"`
	WidenModels      []string `json:"widen_models,omitempty"`
	Profiles         []string `json:"profiles"`
}

func runConfigureModelsCheck(ctx context.Context, a configureArgs, streams IO) int {
	env, err := openDbxEnv(ctx, "", false)
	if err != nil {
		return failRuntime(streams, "configure models --check", err)
	}
	dbxRep, err := buildDatabricksReport(ctx, env, a.all)
	env.close()
	if err != nil {
		return failRuntime(streams, "configure models --check", err)
	}
	in, err := loadPickInput(ctx, "", resolveFlags{})
	if err != nil {
		return failRuntime(streams, "configure models --check", err)
	}
	rep := buildModelDiscoveryCheck(dbxRep, in.Inventory)
	return renderPage(streams, a, rep, nil, formatModelDiscoveryCheckText)
}

func buildModelDiscoveryCheck(dbxRep databricksReport, inv reach.Inventory) modelDiscoveryCheckReport {
	accounts := make([]databricksAccountSummary, 0, len(dbxRep.Checks))
	for _, ch := range dbxRep.Checks {
		ready := 0
		for _, m := range ch.Models {
			if m.Ready && chatWireEligible(route.ProviderDatabricks, m.Wire) {
				ready++
			}
		}
		accounts = append(accounts, databricksAccountSummary{Account: ch.Account, ReadyModels: ready})
	}
	return modelDiscoveryCheckReport{
		Accounts: accounts,
		Group1: []agentModelGroupSummary{
			summarizeAgentSurface("claude", "group1:single-family", route.AgentClaude, "", inv),
			summarizeAgentSurface("codex", "group1:single-family", route.AgentCodex, "", inv),
			summarizeAgentSurface("gemini", "group1:single-family", route.AgentGemini, "", inv),
		},
		Group2: []agentModelGroupSummary{
			summarizeAgentSurface("opencode", "group2:discovery", route.AgentOpencode, "", inv),
			summarizeAgentSurface("copilot", "group2:discovery", route.AgentCopilot, "", inv),
			summarizeAgentSurface("pi", "group2:discovery", "", route.RunnerPi, inv),
		},
	}
}

func summarizeAgentSurface(label, group string, agent route.AgentID, runner route.Runner, inv reach.Inventory) agentModelGroupSummary {
	dbxModels, nativeModels, profSet := map[route.ModelID]bool{}, map[route.ModelID]bool{}, map[string]bool{}
	for _, e := range inv.Entries {
		if (agent != "" && e.Agent != agent) || (runner != "" && e.Runner != runner) {
			continue
		}
		if runner == "" && e.Runner == route.RunnerPi {
			continue
		}
		if e.Provider == route.ProviderDatabricks {
			dbxModels[e.Model] = true
			profSet[string(e.Profile)] = true
		} else {
			nativeModels[e.Model] = true
		}
	}
	var widen []string
	for m := range nativeModels {
		if !dbxModels[m] {
			widen = append(widen, string(m))
		}
	}
	slices.Sort(widen)
	profiles := make([]string, 0, len(profSet))
	profileIDs := make([]route.ProfileID, 0, len(profSet))
	hosts := map[route.ProfileID]string{}
	for p := range profSet {
		pid := route.ProfileID(p)
		profiles = append(profiles, p)
		profileIDs = append(profileIDs, pid)
		if st, ok := inv.Logins[route.ProviderDatabricks.Login(pid)]; ok && st.HostURL != "" {
			hosts[pid] = st.HostURL
		}
	}
	slices.Sort(profiles)
	pref := string(pick.PreferredProfile(profileIDs, hosts, agent, runner))
	return agentModelGroupSummary{
		Target: label, Group: group, PreferredProfile: pref, DatabricksModels: len(dbxModels),
		NativeModels: len(nativeModels), WidenModels: widen, Profiles: profiles,
	}
}

func formatModelDiscoveryCheckText(w io.Writer, rep modelDiscoveryCheckReport) {
	fmt.Fprintf(w, "Databricks accounts (%d):\n", len(rep.Accounts))
	for _, a := range rep.Accounts {
		fmt.Fprintf(w, "  %-32s health=%-4s auth=%-5s ready_chat=%-2d  %s\n",
			a.Account.Profile, a.Account.Auth.Health, a.Account.Auth.Kind, a.ReadyModels, a.Account.HostURL)
	}
	fmt.Fprintln(w, "\nGroup 1 — single-family CLIs (validate own family + widen unserved to native):")
	for _, g := range rep.Group1 {
		line := fmt.Sprintf("  %-10s dbx=%-2d  native=%-2d  profiles=%d", g.Target, g.DatabricksModels, g.NativeModels, len(g.Profiles))
		if len(g.WidenModels) > 0 {
			line += "  widen=" + strings.Join(g.WidenModels, ",")
		}
		fmt.Fprintln(w, line)
	}
	fmt.Fprintln(w, "\nGroup 2 — open-catalog discovery (all validated READY chat endpoints):")
	for _, g := range rep.Group2 {
		line := fmt.Sprintf("  %-10s dbx=%-2d  native=%-2d  profiles=%d", g.Target, g.DatabricksModels, g.NativeModels, len(g.Profiles))
		if g.PreferredProfile != "" {
			line += "  preferred=" + g.PreferredProfile
		}
		fmt.Fprintln(w, line)
	}
}
