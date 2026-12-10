package configure

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
)

type ModelDiscoveryCheckReport struct {
	Accounts []DatabricksAccountSummary `json:"accounts"`
	Group1   []AgentModelGroupSummary   `json:"group1"`
	Group2   []AgentModelGroupSummary   `json:"group2"`
}

type DatabricksAccountSummary struct {
	Account     reach.AccountBinding `json:"account"`
	ReadyModels int                  `json:"ready_models"`
}

type AgentModelGroupSummary struct {
	Target           string   `json:"target"`
	Group            string   `json:"group"`
	PreferredProfile string   `json:"preferred_profile,omitempty"`
	DatabricksModels int      `json:"databricks_models"`
	NativeModels     int      `json:"native_models"`
	WidenModels      []string `json:"widen_models,omitempty"`
	Profiles         []string `json:"profiles"`
}

func SummarizeAgentSurface(label, group string, agent route.AgentID, runner route.Runner, inv reach.Inventory) AgentModelGroupSummary {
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
	auth := map[route.ProfileID]reach.AuthKind{}
	for p := range profSet {
		pid := route.ProfileID(p)
		profiles = append(profiles, p)
		profileIDs = append(profileIDs, pid)
		if st, ok := inv.Logins[route.ProviderDatabricks.Login(pid)]; ok && st.HostURL != "" {
			hosts[pid], auth[pid] = st.HostURL, st.Auth
		}
	}
	slices.Sort(profiles)
	pref := string(pick.PreferredProfile(profileIDs, hosts, auth, agent, runner))
	return AgentModelGroupSummary{
		Target: label, Group: group, PreferredProfile: pref, DatabricksModels: len(dbxModels),
		NativeModels: len(nativeModels), WidenModels: widen, Profiles: profiles,
	}
}

func FormatModelDiscoveryCheckText(w io.Writer, rep ModelDiscoveryCheckReport) {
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
