package configure

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/ops/databricks"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
)

// SplitAssignments separates leading names from key=value pairs; a later duplicate key wins.
func SplitAssignments(pos []string) (names []string, pairs map[string]string) {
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

// SetFields sets JSON-tagged fields of row by name; the row's own type rejects unknown keys and wrong value types.
func SetFields[T any](row T, pairs map[string]string, locked ...string) (T, error) {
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

// ProviderRow is one profile (or a profile-less provider) of the merged registry.
type ProviderRow struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Auth     string           `json:"auth,omitempty"`
	Billing  string           `json:"billing,omitempty"`
	BaseURL  string           `json:"base_url,omitempty"`
	Disabled bool             `json:"disabled"`
	Source   string           `json:"source"`
	Login    string           `json:"login,omitempty"`
}

type ProviderReport struct {
	Changed   bool          `json:"changed"`
	Providers []ProviderRow `json:"providers"`
	Issues    []string      `json:"issues,omitempty"`
}

// ListProviderRows shows a named row even when disabled; unnamed listings hide disabled rows unless all is set.
func ListProviderRows(reg *registry.Registry, filter string, all bool) []ProviderRow {
	source := map[route.ProviderID]string{}
	for _, d := range reg.Drift() {
		source[d.Provider] = "overlay:" + string(d.Kind)
	}
	rows := []ProviderRow{}
	for _, spec := range reg.AllProviders() {
		profiles := reg.Accounts(spec.ID)
		for _, prof := range profiles {
			authKind := cmp.Or(spec.EffectiveAuth(prof).Kind, string(prof.Auth), string(spec.Auth))
			billing := cmp.Or(string(prof.Billing), string(spec.Billing))
			baseURL := cmp.Or(spec.EffectiveEndpoint(prof).BaseURL, prof.BaseURL, spec.BaseURL)
			row := ProviderRow{Provider: spec.ID, Profile: prof.ID, Auth: authKind, Billing: billing,
				BaseURL: baseURL, Disabled: spec.Disabled || prof.Disabled, Source: cmp.Or(source[spec.ID], "default")}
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

func CheckLogins(ctx context.Context, acq *auth.Acquirer, reg *registry.Registry, rows []ProviderRow) []ProviderRow {
	out := slices.Clone(rows)
	for i, row := range out {
		spec, prof, ok := reg.Profile(row.Provider, row.Profile)
		if ok && !row.Disabled {
			out[i].Login = loginState(ctx, acq, spec, prof)
		}
	}
	return out
}

// loginState acquires a credential and reports only where it came from, never its value.
func loginState(ctx context.Context, acq *auth.Acquirer, spec registry.ProviderSpec, prof registry.ProfileSpec) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := acq.Acquire(ctx, spec, prof)
	if err != nil {
		return "failed: " + err.Error()
	}
	if tok.Value == "" && tok.Source != auth.SourceCLI && tok.Source != auth.SourceNone {
		return "failed: empty credential"
	}
	return "ok: " + cmp.Or(tok.Source, tok.Kind)
}

// ProviderOverlayRows reads the stored overlay only (no defaults); it accepts both the keyed and the list layout.
func ProviderOverlayRows(store *vault.Store) (map[route.ProviderID]registry.ProviderSpec, error) {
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

// StoreOverlayJSON hands the document to the configure editor, which validates it before its single write.
func StoreOverlayJSON(store *vault.Store, kind Kind, doc any) (bool, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return false, err
	}
	editor, err := New(store, Options{})
	if err != nil {
		return false, err
	}
	return editor.StoreOverlay(kind, raw)
}

// AgentRow is an agent's effective pin; Source says whether agent-records or the routing table supplies it.
type AgentRow struct {
	table.Pin
	Source string `json:"source"`
}

type AgentsReport struct {
	Changed bool       `json:"changed"`
	DryRun  bool       `json:"dry_run"`
	Agents  []AgentRow `json:"agents"`
}

// SelectAgents returns rows in agent order; name "" or "all" keeps every agent.
func SelectAgents(rows map[route.AgentID]AgentRow, name string) ([]AgentRow, error) {
	every := name == "" || name == "all"
	out := []AgentRow{}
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

// EditAgentPin applies pairs to base and validates the result with the routing table's own pin rules.
func EditAgentPin(base table.Pin, agent route.AgentID, pairs map[string]string) (table.Pin, error) {
	pin, err := SetFields(base, pairs, "agent")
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

// routingDoc is the routing overlay document; its fields are the ones table.LoadJSON reads.
type routingDoc struct {
	Schema     int                           `json:"schema"`
	Pool       route.Pool                    `json:"pool,omitempty"`
	Classifier []string                      `json:"classifier,omitempty"`
	Fallback   route.FallbackMode            `json:"fallback,omitempty"`
	Tiers      table.Defaults                `json:"tiers,omitempty"`
	Pins       map[route.AgentID]table.Pin   `json:"pins,omitempty"`
	Fallbacks  map[route.AgentID][]table.Pin `json:"fallbacks,omitempty"`
	Runners    []table.RunnerDefault         `json:"runner_defaults,omitempty"`
	Pools      route.PoolCatalog             `json:"agent_pools,omitzero"`
	Cursor     uint64                        `json:"cursor"`
}

type RoutingReport struct {
	Source  string     `json:"source"`
	Changed bool       `json:"changed"`
	DryRun  bool       `json:"dry_run"`
	Routing routingDoc `json:"routing"`
}

// LoadRoutingReport reads the stored routing overlay, or the built-in defaults when none is stored or it is invalid.
func LoadRoutingReport(store *vault.Store) (RoutingReport, error) {
	report := RoutingReport{Source: "default"}
	raw := assets.RoutingDefaults()
	if store != nil {
		if stored, found, err := store.GetOverlay(string(Routing)); err == nil && found {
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

// EditRouting sets dotted paths on the whole document, since a stored routing overlay replaces the defaults.
func EditRouting(store *vault.Store, pairs map[string]string, dryRun bool) (RoutingReport, error) {
	report, err := LoadRoutingReport(store)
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
	report.Changed, err = StoreOverlayJSON(store, Routing, json.RawMessage(after))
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

type ProviderModels struct {
	Provider route.ProviderID `json:"provider"`
	Models   []string         `json:"models"`
}

type ModelsReport struct {
	Pins      []table.Pin        `json:"pins"`
	Catalog   []models.ModelMeta `json:"catalog"`
	Providers []ProviderModels   `json:"providers"`
}

type DatabricksReport struct {
	Profiles []dbx.ProfileInfo  `json:"profiles"`
	Checks   []dbx.ProfileCheck `json:"checks"`
	Note     string             `json:"note,omitempty"`
}

type RemoteReport struct {
	Machines []remote.Machine     `json:"machines"`
	Probes   []remote.ProbeResult `json:"probes"`
}
