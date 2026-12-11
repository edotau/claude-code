package databricks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// cliSettingsSection is the Databricks CLI's own settings block, not a profile.
const cliSettingsSection = "__settings__"

// Import actions for one config section.
const (
	ActionAdd    = "add"
	ActionExists = "exists"
	ActionSkip   = "skip"
)

// ImportItem is the plan for one config section; Spec is set only for ActionAdd.
type ImportItem struct {
	Name   string               `json:"name"`
	Host   string               `json:"host,omitempty"`
	Auth   reach.AuthKind       `json:"auth,omitempty"`
	Action string               `json:"action"`
	Reason string               `json:"reason,omitempty"`
	Spec   registry.ProfileSpec `json:"-"`
}

// ExportConfig renders profiles as .databrickscfg sections; only host and auth_type are ever written.
func ExportConfig(infos []ProfileInfo) string {
	var b strings.Builder
	for _, info := range infos {
		if info.Name == cliSettingsSection {
			continue
		}
		fmt.Fprintf(&b, "[%s]\n", info.Name)
		if info.Host != "" {
			fmt.Fprintf(&b, "host = %s\n", info.Host)
		}
		if kind := exportAuthType(info); kind != "" {
			fmt.Fprintf(&b, "auth_type = %s\n", kind)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func exportAuthType(info ProfileInfo) string {
	if info.AuthType != "" {
		return info.AuthType
	}
	switch info.Auth {
	case reach.AuthM2M:
		return "oauth-m2m"
	case reach.AuthPAT:
		return "pat"
	case reach.AuthOAuth:
		return "databricks-cli"
	}
	return ""
}

// PlanImport maps every section of cfg to an add, exists or skip decision against the registry.
func PlanImport(cfg auth.DBXConfig, reg *registry.Registry) []ImportItem {
	var items []ImportItem
	for _, name := range cfg.Names() {
		if name == cliSettingsSection {
			continue
		}
		section, _ := cfg.Section(name)
		item := ImportItem{Name: name, Host: normalizeHost(section.Host), Auth: authFromSection(section)}
		switch _, _, found := registryProfile(reg, name); {
		case !route.ProfileID(name).Valid():
			item.Action, item.Reason = ActionSkip, "name is not filename-safe"
		case found:
			item.Action, item.Reason = ActionExists, "already in the registry"
		case item.Host == "":
			item.Action, item.Reason = ActionSkip, "no host"
		default:
			item.Action = ActionAdd
			item.Spec = registry.ProfileSpec{
				ID: route.ProfileID(name), Provider: route.ProviderDatabricks,
				Endpoint: route.EndpointSpec{Host: item.Host},
				AuthSpec: route.AuthSpec{Kind: string(item.Auth)},
				BaseURL:  item.Host, WorkspaceHost: item.Host, Auth: item.Auth, Billing: meter.BillingAPI,
			}
		}
		items = append(items, item)
	}
	return items
}

// MergeImport adds the planned profiles to the "providers" overlay document and returns the new document.
// base is the merged databricks provider row, used when the overlay has none; no secret is ever written.
func MergeImport(overlay []byte, base registry.ProviderSpec, items []ImportItem) ([]byte, error) {
	rows, err := overlayRows(overlay)
	if err != nil {
		return nil, err
	}
	row, ok := rows[route.ProviderDatabricks]
	if !ok {
		row = base.Clone()
		row.Profiles = nil
	}
	profiles := maps.Clone(row.Profiles)
	if profiles == nil {
		profiles = map[route.ProfileID]registry.ProfileSpec{}
	}
	for _, item := range items {
		if item.Action == ActionAdd {
			profiles[item.Spec.ID] = item.Spec
		}
	}
	row.Profiles = profiles
	rows[route.ProviderDatabricks] = row
	data, err := registry.MarshalOverlay(rows)
	if err != nil {
		return nil, fmt.Errorf("databricks: encode providers overlay: %w", err)
	}
	return data, nil
}

// overlayRows decodes an overlay document (row list or id-keyed object) into rows keyed by provider id.
func overlayRows(overlay []byte) (map[route.ProviderID]registry.ProviderSpec, error) {
	rows := map[route.ProviderID]registry.ProviderSpec{}
	if len(bytes.TrimSpace(overlay)) == 0 {
		return rows, nil
	}
	var doc struct {
		Providers json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(overlay, &doc); err != nil {
		return nil, fmt.Errorf("databricks: decode providers overlay: %w", err)
	}
	raw := bytes.TrimSpace(doc.Providers)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return rows, nil
	}
	if raw[0] == '[' {
		var list []registry.ProviderSpec
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("databricks: decode providers overlay: %w", err)
		}
		for _, row := range list {
			rows[row.ID] = row
		}
		return rows, nil
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("databricks: decode providers overlay: %w", err)
	}
	for id, row := range rows {
		row.ID = id
		rows[id] = row
	}
	return rows, nil
}
