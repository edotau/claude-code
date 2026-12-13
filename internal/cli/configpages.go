package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dbx"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/auth"
	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// runConfigureCopy exposes portable settings copy under configure without colliding with memory migrate.
func runConfigureCopy(ctx context.Context, args []string, streams verb.IO) int {
	return agents.RunCopyUnder("configure copy")(ctx, args, streams)
}

// renderPage writes a page result as JSON or as an 80-column table, after any error.
func renderPage[T any](streams verb.IO, a configureArgs, result T, err error, text func(io.Writer, T)) int {
	if err != nil {
		return verb.FailRuntime(streams, "configure "+a.name, err)
	}
	if a.format == "json" {
		return verb.WriteJSONExit(streams, result)
	}
	text(streams.Out, result)
	return verb.ExitOK
}

func writeTable(w io.Writer, columns []string, rows [][]string) {
	verb.WriteLine(w, ansi.Table{Columns: columns, Rows: rows, MaxWidth: 80, Theme: ansi.ThemeFor(w)}.Render())
}

func runConfigureProvider(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("provider", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := configure.SplitAssignments(pos)
	if len(names) > 1 || (len(pairs) > 0 && len(names) != 1) {
		fmt.Fprintln(streams.Err, "usage: claude-code configure provider [--all] [<profile>]"+
			" [<name> provider=<p> base_url=<u> ...] [--check] [--format text|json]")
		return verb.ExitUsage
	}
	if len(pairs) > 0 {
		return withVault(ctx, streams, a, func(store *vault.Store) (configure.ProviderReport, error) {
			changed, err := storeProviderRow(store, names[0], pairs)
			if err != nil {
				return configure.ProviderReport{}, err
			}
			report, err := buildProviderReport(ctx, store, a, names[0])
			report.Changed = changed
			return report, err
		}, formatProviderText)
	}
	store, done := gateway.OptionalVault(ctx)
	defer done()
	report, err := buildProviderReport(ctx, store, a, strings.Join(names, ""))
	return renderPage(streams, a, report, err, formatProviderText)
}

// buildProviderReport lists registry rows; filter keeps one provider or profile name, --check adds login state.
func buildProviderReport(
	ctx context.Context, store *vault.Store, a configureArgs, filter string,
) (configure.ProviderReport, error) {
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		return configure.ProviderReport{}, err
	}
	report := configure.ProviderReport{Providers: configure.ListProviderRows(reg, filter, a.all), Issues: reg.Issues()}
	if filter != "" && len(report.Providers) == 0 {
		return report, fmt.Errorf("no provider or profile named %q", filter)
	}
	if a.check {
		report.Providers = configure.CheckLogins(ctx, auth.NewAcquirer(store, nil), reg, report.Providers)
	}
	return report, nil
}

// formatProviderText swaps the billing, source and URL columns for LOGIN after --check so rows fit 80 columns.
func formatProviderText(w io.Writer, report configure.ProviderReport) {
	if report.Changed {
		fmt.Fprintln(w, "providers overlay updated")
	}
	checked := slices.ContainsFunc(report.Providers, func(p configure.ProviderRow) bool { return p.Login != "" })
	columns := []string{"PROVIDER", "PROFILE", "AUTH", "STATE", "BILLING", "SOURCE", "BASE URL"}
	if checked {
		columns = append(columns[:4], "LOGIN")
	}
	rows := make([][]string, 0, len(report.Providers))
	for _, p := range report.Providers {
		state := "on"
		if p.Disabled {
			state = "off"
		}
		row := []string{string(p.Provider), string(p.Profile), dbx.OrDash(p.Auth), state}
		if checked {
			rows = append(rows, append(row, dbx.OrDash(p.Login)))
			continue
		}
		rows = append(rows, append(row, dbx.OrDash(p.Billing), p.Source, dbx.OrDash(p.BaseURL)))
	}
	writeTable(w, columns, rows)
	for _, issue := range report.Issues {
		fmt.Fprintln(w, textx.Truncate("note: "+issue, 80))
	}
}

// storeProviderRow upserts one overlay row: with provider=<p> name is a profile of p, otherwise name is a provider.
func storeProviderRow(store *vault.Store, name string, pairs map[string]string) (bool, error) {
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		return false, err
	}
	rows, err := configure.ProviderOverlayRows(store)
	if err != nil {
		return false, err
	}
	pairs = maps.Clone(pairs)
	id := route.ProviderID(cmp.Or(pairs["provider"], name))
	row, stored := rows[id]
	if merged, ok := reg.Provider(id); ok && !stored {
		// An overlay row replaces the default row but keeps its profiles, so only provider fields are seeded.
		row, row.Profiles = merged, nil
	}
	row.ID = id
	if _, isProfile := pairs["provider"]; isProfile {
		delete(pairs, "provider")
		row.Profiles = maps.Clone(row.Profiles)
		if len(pairs) == 1 && pairs["delete"] == "true" {
			delete(row.Profiles, route.ProfileID(name))
		} else {
			profile := row.Profiles[route.ProfileID(name)]
			if profile, err = configure.SetFields(profile, pairs, "id"); err != nil {
				return false, err
			}
			if row.Profiles == nil {
				row.Profiles = map[route.ProfileID]registry.ProfileSpec{}
			}
			row.Profiles[route.ProfileID(name)] = profile
		}
	} else if row, err = configure.SetFields(row, pairs, "id", "profiles"); err != nil {
		return false, err
	}
	rows[id] = registry.Normalize(row)
	raw, err := registry.MarshalOverlay(rows)
	if err != nil {
		return false, err
	}
	return configure.StoreOverlayJSON(store, configure.Providers, json.RawMessage(raw))
}

func runConfigureAgents(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("agents", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := configure.SplitAssignments(pos)
	if len(names) == 1 && a.agent == "" {
		a.agent, names = names[0], nil
	}
	if len(names) > 0 || (len(pairs) > 0 && (a.agent == "" || a.agent == "all")) {
		fmt.Fprintln(streams.Err, "usage: claude-code configure agents [<agent> key=value...]"+
			" [--agent <name|all>] [--dry-run] [--format text|json]")
		return verb.ExitUsage
	}
	if len(pairs) == 0 {
		store, done := gateway.OptionalVault(ctx)
		defer done()
		report, err := buildAgentsReport(store, a, nil)
		return renderPage(streams, a, report, err, formatAgentsText)
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (configure.AgentsReport, error) {
		return buildAgentsReport(store, a, pairs)
	}, formatAgentsText)
}

// buildAgentsReport merges routing pins with agent-records; pairs edit a.agent's record (stored unless --dry-run).
func buildAgentsReport(store *vault.Store, a configureArgs, pairs map[string]string) (configure.AgentsReport, error) {
	report := configure.AgentsReport{DryRun: a.dryRun && len(pairs) > 0, Agents: []configure.AgentRow{}}
	records, err := gateway.LoadAgentRecords(store)
	if err != nil {
		return report, err
	}
	rows, err := effectiveAgentRows(store, records)
	if err != nil {
		return report, err
	}
	if len(pairs) > 0 {
		agent := route.AgentID(a.agent)
		pin, err := configure.EditAgentPin(rows[agent].Pin, agent, pairs)
		if err != nil {
			return report, err
		}
		rows[agent] = configure.AgentRow{Pin: pin, Source: gateway.AgentRecordsOverlay}
		records.Agents[agent] = pin
		if report.Changed, err = storeAgentRecords(store, records, a.dryRun); err != nil {
			return report, err
		}
	}
	report.Agents, err = configure.SelectAgents(rows, a.agent)
	return report, err
}

// effectiveAgentRows starts from the routing table's pins; an agent-records entry replaces its agent's pin.
func effectiveAgentRows(store *vault.Store, records gateway.AgentRecords) (map[route.AgentID]configure.AgentRow, error) {
	tbl, err := gateway.LoadRoutingTable(store)
	if err != nil {
		return nil, err
	}
	rows := map[route.AgentID]configure.AgentRow{}
	for _, pin := range tbl.Pins() {
		rows[pin.Agent] = configure.AgentRow{Pin: pin, Source: "routing"}
	}
	for agent, pin := range records.Agents {
		rows[agent] = configure.AgentRow{Pin: pin, Source: gateway.AgentRecordsOverlay}
	}
	return rows, nil
}

// storeAgentRecords reports whether the stored document differs; with dryRun it compares and writes nothing.
func storeAgentRecords(store *vault.Store, records gateway.AgentRecords, dryRun bool) (bool, error) {
	raw, err := json.Marshal(records)
	if err != nil {
		return false, err
	}
	previous, _, err := store.GetOverlay(gateway.AgentRecordsOverlay)
	if err != nil || bytes.Equal(previous, raw) || dryRun {
		return err == nil && !bytes.Equal(previous, raw), err
	}
	return true, store.SetOverlay(gateway.AgentRecordsOverlay, raw)
}

func formatAgentsText(w io.Writer, report configure.AgentsReport) {
	switch {
	case report.DryRun:
		fmt.Fprintf(w, "dry run: %s not written (would change: %t)\n", gateway.AgentRecordsOverlay, report.Changed)
	case report.Changed:
		fmt.Fprintf(w, "%s overlay updated\n", gateway.AgentRecordsOverlay)
	}
	writeTable(w, []string{"AGENT", "PROVIDER", "PROFILE", "MODEL", "RUNNER", "EFFORT", "SOURCE"}, pinRows(report.Agents))
}

// servedID is the id a table shows for a configured model: the provider's served spelling, not the catalog's.
func servedID(p route.ProviderID, m route.ModelID) string {
	return route.Resolved{Provider: p, Model: m}.DisplayModel()
}

func pinRows(agents []configure.AgentRow) [][]string {
	rows := make([][]string, 0, len(agents))
	for _, r := range agents {
		rows = append(rows, []string{string(r.Agent), string(r.Provider), dbx.OrDash(string(r.Profile)), servedID(r.Provider, r.Model),
			dbx.OrDash(string(r.Runner)), dbx.OrDash(string(r.Effort)), r.Source})
	}
	return rows
}

func runConfigureRouting(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("routing", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := configure.SplitAssignments(pos)
	if len(names) > 0 {
		fmt.Fprintln(streams.Err, "usage: claude-code configure routing [<key>=<value>...] [--dry-run] [--format text|json]")
		fmt.Fprintln(streams.Err, "  keys are dotted paths: pool=auto  cursor=0  pins.claude.model=claude-opus-5-5")
		return verb.ExitUsage
	}
	if len(pairs) == 0 {
		store, done := gateway.OptionalVault(ctx)
		defer done()
		report, err := configure.LoadRoutingReport(store)
		return renderPage(streams, a, report, err, formatRoutingText)
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (configure.RoutingReport, error) {
		return configure.EditRouting(store, pairs, a.dryRun)
	}, formatRoutingText)
}

func formatRoutingText(w io.Writer, report configure.RoutingReport) {
	switch {
	case report.DryRun:
		fmt.Fprintf(w, "dry run: routing not written (would change: %t)\n", report.Changed)
	case report.Changed:
		fmt.Fprintln(w, "routing overlay updated")
	}
	doc := report.Routing
	fmt.Fprintf(w, "source: %s  pool: %s  cursor: %d\n\n", report.Source, cmp.Or(string(doc.Pool), "-"), doc.Cursor)
	pins := make([]configure.AgentRow, 0, len(doc.Pins))
	for _, agent := range slices.Sorted(maps.Keys(doc.Pins)) {
		pin := doc.Pins[agent]
		pin.Agent = agent
		pins = append(pins, configure.AgentRow{Pin: pin, Source: fmt.Sprintf("%d fallback(s)", len(doc.Fallbacks[agent]))})
	}
	writeTable(w, []string{"AGENT", "PROVIDER", "PROFILE", "MODEL", "RUNNER", "EFFORT", "FALLBACKS"}, pinRows(pins))
	var rows [][]string
	for _, tier := range slices.Sorted(maps.Keys(doc.Tiers)) {
		for _, pool := range slices.Sorted(maps.Keys(doc.Tiers[tier])) {
			for i, e := range doc.Tiers[tier][pool] {
				rows = append(rows, []string{string(tier), string(pool), fmt.Sprint(i + 1), string(e.Agent),
					string(e.Provider), servedID(e.Provider, e.Model)})
			}
		}
	}
	fmt.Fprintln(w)
	writeTable(w, []string{"TIER", "POOL", "#", "AGENT", "PROVIDER", "MODEL"}, rows)
}

func runConfigureModels(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("models", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure models", pos, a.format); code != -1 {
		return code
	}
	if a.check {
		return runConfigureModelsCheck(ctx, a, streams)
	}
	store, done := gateway.OptionalVault(ctx)
	defer done()
	report, err := buildModelsReport(store)
	return renderPage(streams, a, report, err, formatModelsText)
}

// buildModelsReport joins the routing pins, the model catalog and each enabled provider's own model list.
func buildModelsReport(store *vault.Store) (configure.ModelsReport, error) {
	report := configure.ModelsReport{Catalog: []models.ModelMeta{}, Providers: []configure.ProviderModels{}}
	tbl, err := gateway.LoadRoutingTable(store)
	if err != nil {
		return report, err
	}
	report.Pins = verb.NonNilSlice(tbl.Pins())
	cat, err := gateway.LoadModelCatalog(store)
	if err != nil {
		return report, err
	}
	for _, id := range cat.IDs() {
		if meta, ok := cat.Lookup(id); ok {
			report.Catalog = append(report.Catalog, meta)
		}
	}
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		return report, err
	}
	for _, spec := range reg.AllProviders() {
		if !spec.Disabled && len(spec.Models) > 0 {
			report.Providers = append(report.Providers, configure.ProviderModels{Provider: spec.ID, Models: spec.Models})
		}
	}
	return report, nil
}

func formatModelsText(w io.Writer, report configure.ModelsReport) {
	pins := make([][]string, 0, len(report.Pins))
	for _, p := range report.Pins {
		pins = append(pins, []string{string(p.Agent), string(p.Provider), dbx.OrDash(string(p.Profile)), servedID(p.Provider, p.Model)})
	}
	writeTable(w, []string{"PINNED AGENT", "PROVIDER", "PROFILE", "MODEL"}, pins)
	fmt.Fprintln(w)
	catalog := make([][]string, 0, len(report.Catalog))
	for _, m := range report.Catalog {
		window := "-"
		if m.ContextWindow > 0 {
			window = fmt.Sprint(m.ContextWindow)
		}
		catalog = append(catalog, []string{string(m.ID), m.Family, string(m.Tier), string(m.Wire), window,
			fmt.Sprint(m.Reasoning)})
	}
	writeTable(w, []string{"CATALOG MODEL", "FAMILY", "TIER", "WIRE", "CONTEXT", "REASONING"}, catalog)
	for _, p := range report.Providers {
		fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("%s: %s", p.Provider, strings.Join(p.Models, ", ")), 80))
	}
}

func runConfigureDatabricks(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("databricks", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure databricks", pos, a.format); code != -1 {
		return code
	}
	if a.only || a.revert {
		return runConfigureDatabricksOnly(ctx, a, streams)
	}
	env, err := dbx.OpenEnv(ctx, "", false)
	if err != nil {
		return verb.FailRuntime(streams, "configure databricks", err)
	}
	env.Close()
	report, err := buildDatabricksReport(ctx, env.Reg, a.all)
	return renderPage(streams, a, report, err, formatDatabricksText)
}

// buildDatabricksReport lists profiles (disabled ones only with --all) and probes sign-in; a failed probe is a note.
// vscodeChecks reads the vault-backed checks, then closes the vault before the Databricks probe can refresh a token.
func vscodeChecks(ctx context.Context) ([]provdbx.ProfileCheck, *models.Catalog, error) {
	env, err := openDbxEnv(ctx)
	if err != nil {
		return nil, nil, err
	}
	cat, _ := gateway.LoadModelCatalog(env.Store)
	google := gateway.GoogleVSCodeChecks(ctx, env.Store, env.Reg, cat)
	env.Close()
	report, err := buildDatabricksReport(ctx, env.Reg, false)
	if err != nil {
		return nil, nil, err
	}
	checks := append(gateway.UltraVSCodeChecks(ctx, nil, env.Reg, cat), report.Checks...)
	checks = append(checks, gateway.AIGatewayVSCodeChecks(ctx, env.Reg, report.Checks)...)
	return append(checks, google...), cat, nil
}

// openDbxEnv opens the default vault (optional) and provider registry for the configure pages.
func openDbxEnv(ctx context.Context) (dbx.Env, error) { return dbx.OpenEnv(ctx, "", false) }

// It takes no vault handle: a probe may refresh an OAuth token under the write lock a caller's read handle blocks.
func buildDatabricksReport(ctx context.Context, reg *registry.Registry, all bool) (configure.DatabricksReport, error) {
	report := configure.DatabricksReport{Profiles: []provdbx.ProfileInfo{}, Checks: []provdbx.ProfileCheck{}}
	infos, err := provdbx.ProfilesWith("", reg)
	if err != nil {
		return report, err
	}
	for _, info := range infos {
		if all || !info.Disabled {
			report.Profiles = append(report.Profiles, info)
		}
	}
	checks, err := dbx.ExecCheck(ctx, dbx.Env{Reg: reg}, "")
	if err != nil {
		report.Note = "sign-in state unavailable: " + err.Error()
	}
	report.Checks = verb.NonNilSlice(checks)
	return report, nil
}

func formatDatabricksText(w io.Writer, report configure.DatabricksReport) {
	verb.WriteLine(w, dbx.FormatProfiles(report.Profiles, ansi.ThemeFor(w)))
	if len(report.Checks) > 0 {
		fmt.Fprintln(w)
		verb.WriteLine(w, provdbx.FormatCheckTableWithTheme(report.Checks, ansi.ThemeFor(w)))
	}
	if report.Note != "" {
		fmt.Fprintln(w, textx.Truncate(report.Note, 80))
	}
}

func runConfigureRemote(ctx context.Context, args []string, streams verb.IO) int {
	a, pos, code := parseConfigure("remote", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure remote", pos, a.format); code != -1 {
		return code
	}
	client := remoteArgs{}.client()
	machines, err := client.Machines(ctx)
	report := configure.RemoteReport{Machines: verb.NonNilSlice(machines), Probes: []remote.ProbeResult{}}
	if err == nil {
		targets, _ := remote.ProbeTargets(machines, nil)
		report.Probes = verb.NonNilSlice(remote.ProbeMachines(ctx, client, targets))
	}
	return renderPage(streams, a, report, err, formatRemoteText)
}

func formatRemoteText(w io.Writer, report configure.RemoteReport) {
	reach := map[string]string{}
	for _, p := range report.Probes {
		reach[p.Machine] = "ok"
		if !p.OK {
			reach[p.Machine] = "failed: " + p.Reason
		}
	}
	rows := make([][]string, 0, len(report.Machines))
	for _, m := range report.Machines {
		rows = append(rows, []string{m.Name, m.OS, fmt.Sprint(m.Online), cmp.Or(reach[m.DNSName], "-"), remote.MachineNotes(m)})
	}
	writeTable(w, []string{"NAME", "OS", "ONLINE", "SSH", "NOTES"}, rows)
}
