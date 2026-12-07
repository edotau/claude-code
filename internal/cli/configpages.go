package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/ops/configure"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
)

// agentRecordsOverlay is the vault overlay that holds per-agent routing and model pins.
const agentRecordsOverlay = "agent-records"

// optionalVault returns a nil store when the vault cannot be opened, so read-only pages show built-in defaults.
func optionalVault(ctx context.Context) (*vault.Store, func()) {
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return nil, func() {}
	}
	return store, func() { _ = store.Close() }
}

// renderPage writes a page result as JSON or as an 80-column table, after any error.
func renderPage[T any](streams IO, a configureArgs, result T, err error, text func(io.Writer, T)) int {
	if err != nil {
		return failRuntime(streams, "configure "+a.name, err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, result)
	}
	text(streams.Out, result)
	return ExitOK
}

func writeTable(w io.Writer, columns []string, rows [][]string) {
	writeLine(w, ansi.Table{Columns: columns, Rows: rows, MaxWidth: 80, Theme: ansi.ThemeFor(w)}.Render())
}

// splitAssignments separates leading names from key=value pairs; a later duplicate key wins.
func splitAssignments(pos []string) (names []string, pairs map[string]string) {
	pairs = map[string]string{}
	for _, arg := range pos {
		if key, value, ok := strings.Cut(arg, "="); ok && key != "" {
			pairs[key] = value
			continue
		}
		names = append(names, arg)
	}
	return names, pairs
}

// setFields sets JSON-tagged fields of row by name; the row's own type rejects unknown keys and wrong value types.
func setFields[T any](row T, pairs map[string]string, locked ...string) (T, error) {
	raw, err := json.Marshal(row)
	if err != nil {
		return row, err
	}
	for _, key := range slices.Sorted(maps.Keys(pairs)) {
		if slices.Contains(locked, key) {
			return row, fmt.Errorf("%s cannot be set here", key)
		}
		next, err := setField[T](raw, key, pairs[key])
		if err != nil {
			return row, err
		}
		raw = next
	}
	var out T
	return out, json.Unmarshal(raw, &out)
}

// setField tries value as JSON (true, 3, [..]) and then as a plain string, keeping the first the type accepts.
func setField[T any](raw []byte, key, value string) ([]byte, error) {
	quoted, _ := json.Marshal(value)
	candidates := []json.RawMessage{quoted}
	if json.Valid([]byte(value)) {
		candidates = []json.RawMessage{json.RawMessage(value), quoted}
	}
	var lastErr error
	for _, candidate := range candidates {
		doc := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
		doc[key] = candidate
		next, err := json.Marshal(doc)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(next))
		dec.DisallowUnknownFields()
		var probe T
		if lastErr = dec.Decode(&probe); lastErr == nil {
			return next, nil
		}
	}
	return nil, fmt.Errorf("%s=%s: %w", key, value, lastErr)
}

// providerRow is one profile (or a profile-less provider) of the merged registry.
type providerRow struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Auth     string           `json:"auth,omitempty"`
	Billing  string           `json:"billing,omitempty"`
	BaseURL  string           `json:"base_url,omitempty"`
	Disabled bool             `json:"disabled"`
	Source   string           `json:"source"`
	Login    string           `json:"login,omitempty"`
}

type providerReport struct {
	Changed   bool          `json:"changed"`
	Providers []providerRow `json:"providers"`
	Issues    []string      `json:"issues,omitempty"`
}

func runConfigureProvider(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("provider", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := splitAssignments(pos)
	if len(names) > 1 || (len(pairs) > 0 && len(names) != 1) {
		fmt.Fprintln(streams.Err, "usage: claude-code configure provider [--all] [<profile>]"+
			" [<name> provider=<p> base_url=<u> ...] [--check] [--format text|json]")
		return ExitUsage
	}
	if len(pairs) > 0 {
		return withVault(ctx, streams, a, func(store *vault.Store) (providerReport, error) {
			changed, err := storeProviderRow(store, names[0], pairs)
			if err != nil {
				return providerReport{}, err
			}
			report, err := buildProviderReport(ctx, store, a, names[0])
			report.Changed = changed
			return report, err
		}, formatProviderText)
	}
	store, done := optionalVault(ctx)
	defer done()
	report, err := buildProviderReport(ctx, store, a, strings.Join(names, ""))
	return renderPage(streams, a, report, err, formatProviderText)
}

// buildProviderReport lists registry rows; filter keeps one provider or profile name, --check adds login state.
func buildProviderReport(
	ctx context.Context, store *vault.Store, a configureArgs, filter string,
) (providerReport, error) {
	reg, err := loadProviderRegistry(store)
	if err != nil {
		return providerReport{}, err
	}
	report := providerReport{Providers: listProviderRows(reg, filter, a.all), Issues: reg.Issues()}
	if filter != "" && len(report.Providers) == 0 {
		return report, fmt.Errorf("no provider or profile named %q", filter)
	}
	if a.check {
		report.Providers = checkLogins(ctx, auth.NewAcquirer(store, nil), reg, report.Providers)
	}
	return report, nil
}

// listProviderRows shows a named row even when disabled; unnamed listings hide disabled rows unless all is set.
func listProviderRows(reg *registry.Registry, filter string, all bool) []providerRow {
	source := map[route.ProviderID]string{}
	for _, d := range reg.Drift() {
		source[d.Provider] = "overlay:" + string(d.Kind)
	}
	rows := []providerRow{}
	for _, spec := range reg.AllProviders() {
		profiles := reg.AllProfiles(spec.ID)
		if len(profiles) == 0 {
			profiles = []registry.ProfileSpec{spec.SelfProfile()}
		}
		for _, prof := range profiles {
			row := providerRow{Provider: spec.ID, Profile: prof.ID, Auth: string(prof.Auth), Billing: string(prof.Billing),
				BaseURL: prof.BaseURL, Disabled: spec.Disabled || prof.Disabled, Source: cmpOr(source[spec.ID], "default")}
			keep := all || !row.Disabled
			if filter != "" {
				keep = filter == string(spec.ID) || filter == string(prof.ID)
			}
			if keep {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

func checkLogins(ctx context.Context, acq *auth.Acquirer, reg *registry.Registry, rows []providerRow) []providerRow {
	out := slices.Clone(rows)
	for i, row := range out {
		spec, prof, ok := reg.Profile(row.Provider, row.Profile)
		if ok && !row.Disabled {
			out[i].Login = loginState(ctx, acq, spec, prof)
		}
	}
	return out
}

func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// loginState acquires a credential and reports only where it came from, never its value.
func loginState(ctx context.Context, acq *auth.Acquirer, spec registry.ProviderSpec, prof registry.ProfileSpec) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := acq.Acquire(ctx, spec, prof)
	if err != nil {
		return "failed: " + err.Error()
	}
	if tok.Value == "" {
		return "failed: empty credential"
	}
	return "ok: " + cmpOr(tok.Source, tok.Kind)
}

// formatProviderText swaps the billing, source and URL columns for LOGIN after --check so rows fit 80 columns.
func formatProviderText(w io.Writer, report providerReport) {
	if report.Changed {
		fmt.Fprintln(w, "providers overlay updated")
	}
	checked := slices.ContainsFunc(report.Providers, func(p providerRow) bool { return p.Login != "" })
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
		row := []string{string(p.Provider), string(p.Profile), dbxOrDash(p.Auth), state}
		if checked {
			rows = append(rows, append(row, dbxOrDash(p.Login)))
			continue
		}
		rows = append(rows, append(row, dbxOrDash(p.Billing), p.Source, dbxOrDash(p.BaseURL)))
	}
	writeTable(w, columns, rows)
	for _, issue := range report.Issues {
		fmt.Fprintln(w, truncate80("note: "+issue, 80))
	}
}

// storeProviderRow upserts one overlay row: with provider=<p> name is a profile of p, otherwise name is a provider.
func storeProviderRow(store *vault.Store, name string, pairs map[string]string) (bool, error) {
	reg, err := loadProviderRegistry(store)
	if err != nil {
		return false, err
	}
	rows, err := providerOverlayRows(store)
	if err != nil {
		return false, err
	}
	pairs = maps.Clone(pairs)
	id := route.ProviderID(cmpOr(pairs["provider"], name))
	row, stored := rows[id]
	if merged, ok := reg.Provider(id); ok && !stored {
		// An overlay row replaces the default row but keeps its profiles, so only provider fields are seeded.
		row, row.Profiles = merged, nil
	}
	row.ID = id
	if _, isProfile := pairs["provider"]; isProfile {
		delete(pairs, "provider")
		profile := row.Profiles[route.ProfileID(name)]
		if profile, err = setFields(profile, pairs, "id"); err != nil {
			return false, err
		}
		row.Profiles = maps.Clone(row.Profiles)
		if row.Profiles == nil {
			row.Profiles = map[route.ProfileID]registry.ProfileSpec{}
		}
		row.Profiles[route.ProfileID(name)] = profile
	} else if row, err = setFields(row, pairs, "id", "profiles"); err != nil {
		return false, err
	}
	rows[id] = row
	doc := map[string]any{"schema": registry.SchemaVersion, "providers": rows}
	return storeOverlayJSON(store, configure.Providers, doc)
}

// providerOverlayRows reads the stored overlay only (no defaults); it accepts both the keyed and the list layout.
func providerOverlayRows(store *vault.Store) (map[route.ProviderID]registry.ProviderSpec, error) {
	rows := map[route.ProviderID]registry.ProviderSpec{}
	raw, found, err := store.GetOverlay(registry.OverlayName)
	if err != nil || !found {
		return rows, err
	}
	var doc struct {
		Providers json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("stored providers overlay: %w", err)
	}
	var list []registry.ProviderSpec
	if json.Unmarshal(doc.Providers, &list) == nil {
		for _, row := range list {
			rows[row.ID] = row
		}
		return rows, nil
	}
	if err := json.Unmarshal(doc.Providers, &rows); err != nil {
		return nil, fmt.Errorf("stored providers overlay: %w", err)
	}
	return rows, nil
}

// storeOverlayJSON hands the document to the configure editor, which validates it before its single write.
func storeOverlayJSON(store *vault.Store, kind configure.Kind, doc any) (bool, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return false, err
	}
	editor, err := configure.New(store, configure.Options{})
	if err != nil {
		return false, err
	}
	return editor.StoreOverlay(kind, raw)
}

// agentRecords is the agent-records overlay document: one pin per agent.
type agentRecords struct {
	Schema int                         `json:"schema"`
	Agents map[route.AgentID]table.Pin `json:"agents"`
}

// agentRow is an agent's effective pin; Source says whether agent-records or the routing table supplies it.
type agentRow struct {
	table.Pin
	Source string `json:"source"`
}

type agentsReport struct {
	Changed bool       `json:"changed"`
	DryRun  bool       `json:"dry_run"`
	Agents  []agentRow `json:"agents"`
}

func runConfigureAgents(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("agents", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := splitAssignments(pos)
	if len(names) == 1 && a.agent == "" {
		a.agent, names = names[0], nil
	}
	if len(names) > 0 || (len(pairs) > 0 && (a.agent == "" || a.agent == "all")) {
		fmt.Fprintln(streams.Err, "usage: claude-code configure agents [<agent> key=value...]"+
			" [--agent <name|all>] [--dry-run] [--format text|json]")
		return ExitUsage
	}
	if len(pairs) == 0 {
		store, done := optionalVault(ctx)
		defer done()
		report, err := buildAgentsReport(store, a, nil)
		return renderPage(streams, a, report, err, formatAgentsText)
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (agentsReport, error) {
		return buildAgentsReport(store, a, pairs)
	}, formatAgentsText)
}

// buildAgentsReport merges routing pins with agent-records; pairs edit a.agent's record (stored unless --dry-run).
func buildAgentsReport(store *vault.Store, a configureArgs, pairs map[string]string) (agentsReport, error) {
	report := agentsReport{DryRun: a.dryRun && len(pairs) > 0, Agents: []agentRow{}}
	records, err := loadAgentRecords(store)
	if err != nil {
		return report, err
	}
	rows, err := effectiveAgentRows(store, records)
	if err != nil {
		return report, err
	}
	if len(pairs) > 0 {
		agent := route.AgentID(a.agent)
		pin, err := editAgentPin(rows[agent].Pin, agent, pairs)
		if err != nil {
			return report, err
		}
		rows[agent] = agentRow{Pin: pin, Source: agentRecordsOverlay}
		records.Agents[agent] = pin
		if report.Changed, err = storeAgentRecords(store, records, a.dryRun); err != nil {
			return report, err
		}
	}
	report.Agents, err = selectAgents(rows, a.agent)
	return report, err
}

// selectAgents returns rows in agent order; name "" or "all" keeps every agent.
func selectAgents(rows map[route.AgentID]agentRow, name string) ([]agentRow, error) {
	every := name == "" || name == "all"
	out := []agentRow{}
	for _, agent := range slices.Sorted(maps.Keys(rows)) {
		if every || name == string(agent) {
			out = append(out, rows[agent])
		}
	}
	if len(out) == 0 && !every {
		return out, fmt.Errorf("no pin or record for agent %q", name)
	}
	return out, nil
}

// effectiveAgentRows starts from the routing table's pins; an agent-records entry replaces its agent's pin.
func effectiveAgentRows(store *vault.Store, records agentRecords) (map[route.AgentID]agentRow, error) {
	tbl, err := loadRoutingTable(store)
	if err != nil {
		return nil, err
	}
	rows := map[route.AgentID]agentRow{}
	for _, pin := range tbl.Pins() {
		rows[pin.Agent] = agentRow{Pin: pin, Source: "routing"}
	}
	for agent, pin := range records.Agents {
		rows[agent] = agentRow{Pin: pin, Source: agentRecordsOverlay}
	}
	return rows, nil
}

// editAgentPin applies pairs to base and validates the result with the routing table's own pin rules.
func editAgentPin(base table.Pin, agent route.AgentID, pairs map[string]string) (table.Pin, error) {
	pin, err := setFields(base, pairs, "agent")
	if err != nil {
		return pin, err
	}
	pin.Agent = agent
	var empty *table.Table
	if _, err := empty.WithPins(map[route.AgentID]table.Pin{agent: pin}); err != nil {
		return pin, err
	}
	return pin, nil
}

func loadAgentRecords(store *vault.Store) (agentRecords, error) {
	records := agentRecords{Schema: 1, Agents: map[route.AgentID]table.Pin{}}
	if store == nil {
		return records, nil
	}
	raw, found, err := store.GetOverlay(agentRecordsOverlay)
	if err != nil || !found {
		return records, err
	}
	if err := json.Unmarshal(raw, &records); err != nil {
		return records, fmt.Errorf("stored %s overlay: %w", agentRecordsOverlay, err)
	}
	if records.Agents == nil {
		records.Agents = map[route.AgentID]table.Pin{}
	}
	return records, nil
}

// storeAgentRecords reports whether the stored document differs; with dryRun it compares and writes nothing.
func storeAgentRecords(store *vault.Store, records agentRecords, dryRun bool) (bool, error) {
	raw, err := json.Marshal(records)
	if err != nil {
		return false, err
	}
	previous, _, err := store.GetOverlay(agentRecordsOverlay)
	if err != nil || bytes.Equal(previous, raw) || dryRun {
		return err == nil && !bytes.Equal(previous, raw), err
	}
	return true, store.SetOverlay(agentRecordsOverlay, raw)
}

func formatAgentsText(w io.Writer, report agentsReport) {
	switch {
	case report.DryRun:
		fmt.Fprintf(w, "dry run: %s not written (would change: %t)\n", agentRecordsOverlay, report.Changed)
	case report.Changed:
		fmt.Fprintf(w, "%s overlay updated\n", agentRecordsOverlay)
	}
	writeTable(w, []string{"AGENT", "PROVIDER", "PROFILE", "MODEL", "RUNNER", "EFFORT", "SOURCE"}, pinRows(report.Agents))
}

func pinRows(agents []agentRow) [][]string {
	rows := make([][]string, 0, len(agents))
	for _, r := range agents {
		rows = append(rows, []string{string(r.Agent), string(r.Provider), dbxOrDash(string(r.Profile)), string(r.Model),
			dbxOrDash(string(r.Runner)), dbxOrDash(string(r.Effort)), r.Source})
	}
	return rows
}

// routingDoc is the routing overlay document; its fields are the ones table.LoadJSON reads.
type routingDoc struct {
	Schema    int                           `json:"schema"`
	Pool      route.Pool                    `json:"pool,omitempty"`
	Tiers     table.Defaults                `json:"tiers,omitempty"`
	Pins      map[route.AgentID]table.Pin   `json:"pins,omitempty"`
	Fallbacks map[route.AgentID][]table.Pin `json:"fallbacks,omitempty"`
	Cursor    uint64                        `json:"cursor"`
}

type routingReport struct {
	Source  string     `json:"source"`
	Changed bool       `json:"changed"`
	DryRun  bool       `json:"dry_run"`
	Routing routingDoc `json:"routing"`
}

func runConfigureRouting(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("routing", args, streams)
	if code != -1 {
		return code
	}
	names, pairs := splitAssignments(pos)
	if len(names) > 0 {
		fmt.Fprintln(streams.Err, "usage: claude-code configure routing [<key>=<value>...] [--dry-run] [--format text|json]")
		fmt.Fprintln(streams.Err, "  keys are dotted paths: pool=auto  cursor=0  pins.claude.model=claude-opus-5-5")
		return ExitUsage
	}
	if len(pairs) == 0 {
		store, done := optionalVault(ctx)
		defer done()
		report, err := loadRoutingReport(store)
		return renderPage(streams, a, report, err, formatRoutingText)
	}
	return withVault(ctx, streams, a, func(store *vault.Store) (routingReport, error) {
		return editRouting(store, pairs, a.dryRun)
	}, formatRoutingText)
}

// loadRoutingReport reads the stored routing overlay, or the built-in defaults when none is stored or it is invalid.
func loadRoutingReport(store *vault.Store) (routingReport, error) {
	report := routingReport{Source: "default"}
	raw := assets.RoutingDefaults()
	if store != nil {
		if stored, found, err := store.GetOverlay(string(configure.Routing)); err == nil && found {
			if _, err := table.LoadJSON(stored); err == nil {
				raw, report.Source = stored, "overlay"
			}
		}
	}
	if err := json.Unmarshal(raw, &report.Routing); err != nil {
		return report, fmt.Errorf("routing document: %w", err)
	}
	return report, nil
}

// editRouting sets dotted paths on the whole document, since a stored routing overlay replaces the defaults.
func editRouting(store *vault.Store, pairs map[string]string, dryRun bool) (routingReport, error) {
	report, err := loadRoutingReport(store)
	if err != nil {
		return report, err
	}
	before, err := json.Marshal(report.Routing)
	if err != nil {
		return report, err
	}
	after, err := setPaths(before, pairs)
	if err != nil {
		return report, err
	}
	if _, err := table.LoadJSON(after); err != nil {
		return report, err
	}
	report.Routing = routingDoc{}
	if err := json.Unmarshal(after, &report.Routing); err != nil {
		return report, err
	}
	report.DryRun, report.Changed = dryRun, !bytes.Equal(before, after) || report.Source != "overlay"
	if dryRun {
		return report, nil
	}
	report.Source = "overlay"
	report.Changed, err = storeOverlayJSON(store, configure.Routing, json.RawMessage(after))
	return report, err
}

// setPaths applies each dotted key to a copy of the JSON document, in key order so the result is stable.
func setPaths(raw []byte, pairs map[string]string) ([]byte, error) {
	doc := map[string]any{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	for _, key := range slices.Sorted(maps.Keys(pairs)) {
		if err := setPath(doc, strings.Split(key, "."), pairs[key]); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	return json.Marshal(doc)
}

// setPath sets a nested key; the value is JSON when it parses (numbers, lists, objects), else a string.
func setPath(doc map[string]any, path []string, value string) error {
	for _, key := range path[:len(path)-1] {
		child, ok := doc[key].(map[string]any)
		if doc[key] != nil && !ok {
			return fmt.Errorf("%q is not an object", key)
		}
		if child == nil {
			child = map[string]any{}
			doc[key] = child
		}
		doc = child
	}
	var parsed any
	if json.Unmarshal([]byte(value), &parsed) != nil {
		parsed = value
	}
	if path[len(path)-1] == "" {
		return errors.New("empty key")
	}
	doc[path[len(path)-1]] = parsed
	return nil
}

func formatRoutingText(w io.Writer, report routingReport) {
	switch {
	case report.DryRun:
		fmt.Fprintf(w, "dry run: routing not written (would change: %t)\n", report.Changed)
	case report.Changed:
		fmt.Fprintln(w, "routing overlay updated")
	}
	doc := report.Routing
	fmt.Fprintf(w, "source: %s  pool: %s  cursor: %d\n\n", report.Source, cmpOr(string(doc.Pool), "-"), doc.Cursor)
	pins := make([]agentRow, 0, len(doc.Pins))
	for _, agent := range slices.Sorted(maps.Keys(doc.Pins)) {
		pin := doc.Pins[agent]
		pin.Agent = agent
		pins = append(pins, agentRow{Pin: pin, Source: fmt.Sprintf("%d fallback(s)", len(doc.Fallbacks[agent]))})
	}
	writeTable(w, []string{"AGENT", "PROVIDER", "PROFILE", "MODEL", "RUNNER", "EFFORT", "FALLBACKS"}, pinRows(pins))
	var rows [][]string
	for _, tier := range slices.Sorted(maps.Keys(doc.Tiers)) {
		for _, pool := range slices.Sorted(maps.Keys(doc.Tiers[tier])) {
			for i, e := range doc.Tiers[tier][pool] {
				rows = append(rows, []string{string(tier), string(pool), fmt.Sprint(i + 1), string(e.Agent),
					string(e.Provider), string(e.Model)})
			}
		}
	}
	fmt.Fprintln(w)
	writeTable(w, []string{"TIER", "POOL", "#", "AGENT", "PROVIDER", "MODEL"}, rows)
}

type providerModels struct {
	Provider route.ProviderID `json:"provider"`
	Models   []string         `json:"models"`
}

type modelsReport struct {
	Pins      []table.Pin        `json:"pins"`
	Catalog   []models.ModelMeta `json:"catalog"`
	Providers []providerModels   `json:"providers"`
}

func runConfigureModels(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("models", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure models", pos, a.format); code != -1 {
		return code
	}
	if a.check {
		return runConfigureModelsCheck(ctx, a, streams)
	}
	store, done := optionalVault(ctx)
	defer done()
	report, err := buildModelsReport(store)
	return renderPage(streams, a, report, err, formatModelsText)
}

// buildModelsReport joins the routing pins, the model catalog and each enabled provider's own model list.
func buildModelsReport(store *vault.Store) (modelsReport, error) {
	report := modelsReport{Catalog: []models.ModelMeta{}, Providers: []providerModels{}}
	tbl, err := loadRoutingTable(store)
	if err != nil {
		return report, err
	}
	report.Pins = nonNilSlice(tbl.Pins())
	cat, err := loadModelCatalog(store)
	if err != nil {
		return report, err
	}
	for _, id := range cat.IDs() {
		if meta, ok := cat.Lookup(id); ok {
			report.Catalog = append(report.Catalog, meta)
		}
	}
	reg, err := loadProviderRegistry(store)
	if err != nil {
		return report, err
	}
	for _, spec := range reg.AllProviders() {
		if !spec.Disabled && len(spec.Models) > 0 {
			report.Providers = append(report.Providers, providerModels{Provider: spec.ID, Models: spec.Models})
		}
	}
	return report, nil
}

func formatModelsText(w io.Writer, report modelsReport) {
	pins := make([][]string, 0, len(report.Pins))
	for _, p := range report.Pins {
		pins = append(pins, []string{string(p.Agent), string(p.Provider), dbxOrDash(string(p.Profile)), string(p.Model)})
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
		fmt.Fprintln(w, truncate80(fmt.Sprintf("%s: %s", p.Provider, strings.Join(p.Models, ", ")), 80))
	}
}

type databricksReport struct {
	Profiles []dbx.ProfileInfo  `json:"profiles"`
	Checks   []dbx.ProfileCheck `json:"checks"`
	Note     string             `json:"note,omitempty"`
}

func runConfigureDatabricks(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("databricks", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure databricks", pos, a.format); code != -1 {
		return code
	}
	env, err := openDbxEnv(ctx, "", false)
	if err != nil {
		return failRuntime(streams, "configure databricks", err)
	}
	defer env.close()
	report, err := buildDatabricksReport(ctx, env, a.all)
	return renderPage(streams, a, report, err, formatDatabricksText)
}

// buildDatabricksReport lists profiles (disabled ones only with --all) and probes sign-in; a failed probe is a note.
func buildDatabricksReport(ctx context.Context, env dbxEnv, all bool) (databricksReport, error) {
	report := databricksReport{Profiles: []dbx.ProfileInfo{}, Checks: []dbx.ProfileCheck{}}
	infos, err := dbx.ProfilesWith("", env.reg)
	if err != nil {
		return report, err
	}
	for _, info := range infos {
		if all || !info.Disabled {
			report.Profiles = append(report.Profiles, info)
		}
	}
	checks, err := execDbxCheck(ctx, env, "")
	if err != nil {
		report.Note = "sign-in state unavailable: " + err.Error()
	}
	report.Checks = nonNilSlice(checks)
	return report, nil
}

func formatDatabricksText(w io.Writer, report databricksReport) {
	writeLine(w, formatDbxProfiles(report.Profiles, ansi.ThemeFor(w)))
	if len(report.Checks) > 0 {
		fmt.Fprintln(w)
		writeLine(w, dbx.FormatCheckTableWithTheme(report.Checks, ansi.ThemeFor(w)))
	}
	if report.Note != "" {
		fmt.Fprintln(w, truncate80(report.Note, 80))
	}
}

type remoteReport struct {
	Machines []remote.Machine     `json:"machines"`
	Probes   []remote.ProbeResult `json:"probes"`
}

func runConfigureRemote(ctx context.Context, args []string, streams IO) int {
	a, pos, code := parseConfigure("remote", args, streams)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "configure remote", pos, a.format); code != -1 {
		return code
	}
	client := remoteArgs{}.client()
	machines, err := client.Machines(ctx)
	report := remoteReport{Machines: nonNilSlice(machines), Probes: []remote.ProbeResult{}}
	if err == nil {
		targets, _ := probeTargets(machines, nil)
		report.Probes = nonNilSlice(probeMachines(ctx, client, targets))
	}
	return renderPage(streams, a, report, err, formatRemoteText)
}

func formatRemoteText(w io.Writer, report remoteReport) {
	reach := map[string]string{}
	for _, p := range report.Probes {
		reach[p.Machine] = "ok"
		if !p.OK {
			reach[p.Machine] = "failed: " + p.Reason
		}
	}
	rows := make([][]string, 0, len(report.Machines))
	for _, m := range report.Machines {
		rows = append(rows, []string{m.Name, m.OS, fmt.Sprint(m.Online), cmpOr(reach[m.DNSName], "-"), machineNotes(m)})
	}
	writeTable(w, []string{"NAME", "OS", "ONLINE", "SSH", "NOTES"}, rows)
}
