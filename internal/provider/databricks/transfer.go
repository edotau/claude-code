package databricks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/store/vault"
)

// cliSettingsSection is the Databricks CLI's own settings block, not a profile.
const cliSettingsSection = "__settings__"

// ImportSchemaVersion is the JSON schema version of ImportReport.
const ImportSchemaVersion = 1

// Import actions for config sections and host-grouped workspaces.
const (
	ActionAdd    = "add"
	ActionUpdate = "update"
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

// ImportWorkspace summarizes one host-grouped Databricks workspace without secret values.
type ImportWorkspace struct {
	Profile    route.ProfileID      `json:"profile"`
	Host       string               `json:"host"`
	Sections   []string             `json:"sections"`
	ClientID   string               `json:"client_id,omitempty"`
	SecretRefs []string             `json:"secret_refs,omitempty"`
	Action     string               `json:"action"`
	Spec       registry.ProfileSpec `json:"-"`
}

// ImportReport summarizes a host-grouped Databricks config import and vault cleanup.
type ImportReport struct {
	Schema         int               `json:"schema"`
	Applied        bool              `json:"applied"`
	Workspaces     []ImportWorkspace `json:"workspaces"`
	Skipped        []ImportItem      `json:"skipped,omitempty"`
	PurgedProfiles []route.ProfileID `json:"purged_profiles,omitempty"`
	PurgedSecrets  []string          `json:"purged_secrets,omitempty"`
}

type hostImportGroup struct {
	host     string
	sections []auth.DBXSection
}

type pendingSeal struct {
	name  string
	value string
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

// MergeImport overlays ActionAdd items onto the providers document without writing secret values.
func MergeImport(overlay []byte, base registry.ProviderSpec, items []ImportItem) ([]byte, error) {
	rows, err := registry.ParseOverlay(overlay)
	if err != nil {
		return nil, fmt.Errorf("databricks: decode providers overlay: %w", err)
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

// ImportAndSeal groups cfg sections by workspace host, seals only secrets into store, and purges duplicate entries.
func ImportAndSeal(
	ctx context.Context, cfg auth.DBXConfig, store *vault.Store, reg *registry.Registry, apply bool,
) (ImportReport, error) {
	if apply && store == nil {
		return ImportReport{}, errors.New("databricks: import --apply requires an open vault")
	}
	groups, skipped := groupConfigByHost(cfg)
	used := make(map[route.ProfileID]bool, len(groups))
	workspaces := make([]ImportWorkspace, 0, len(groups))
	var seals []pendingSeal
	for _, g := range groups {
		wsID := chooseWorkspaceID(g, reg, used)
		used[wsID] = true
		ws, wsSeals := buildImportWorkspace(ctx, store, wsID, g, reg)
		workspaces = append(workspaces, ws)
		seals = append(seals, wsSeals...)
	}
	report := ImportReport{
		Schema:     ImportSchemaVersion,
		Applied:    apply,
		Workspaces: workspaces,
		Skipped:    skipped,
	}
	doc, retained, purgedProfiles, err := planWorkspaceOverlay(store, reg, workspaces)
	if err != nil {
		return ImportReport{}, err
	}
	report.PurgedProfiles = purgedProfiles
	purgedSecrets, err := collectObsoleteSecrets(store, workspaces, retained, purgedProfiles)
	if err != nil {
		return ImportReport{}, err
	}
	report.PurgedSecrets = purgedSecrets
	if !apply {
		return report, nil
	}
	if err := applyWorkspaceImport(ctx, store, doc, seals, purgedSecrets); err != nil {
		return ImportReport{}, err
	}
	return report, nil
}

func groupConfigByHost(cfg auth.DBXConfig) ([]hostImportGroup, []ImportItem) {
	var groups []hostImportGroup
	var skipped []ImportItem
	byHost := map[string]int{}
	for _, name := range cfg.Names() {
		if name == cliSettingsSection {
			continue
		}
		sec, ok := cfg.Section(name)
		if !ok {
			continue
		}
		host := NormalizeWorkspaceHost(sec.Host)
		if !route.ProfileID(name).Valid() {
			skipped = append(skipped, ImportItem{
				Name: name, Host: host, Auth: authFromSection(sec),
				Action: ActionSkip, Reason: "name is not filename-safe",
			})
			continue
		}
		if host == "" {
			skipped = append(skipped, ImportItem{
				Name: name, Auth: authFromSection(sec), Action: ActionSkip, Reason: "no host",
			})
			continue
		}
		if idx, exists := byHost[host]; exists {
			groups[idx].sections = append(groups[idx].sections, sec)
			continue
		}
		byHost[host] = len(groups)
		groups = append(groups, hostImportGroup{host: host, sections: []auth.DBXSection{sec}})
	}
	return groups, skipped
}

func chooseWorkspaceID(g hostImportGroup, reg *registry.Registry, used map[route.ProfileID]bool) route.ProfileID {
	for _, canonical := range []string{"dev", "qa", "prod"} {
		id := route.ProfileID(canonical)
		if used[id] {
			continue
		}
		if groupHasExactName(g.sections, canonical) || registryMatchesCanonicalHost(reg, canonical, g.host) {
			return id
		}
	}
	var nonSP, all []route.ProfileID
	for _, sec := range g.sections {
		id := route.ProfileID(sec.Name)
		if !id.Valid() || used[id] {
			continue
		}
		all = append(all, id)
		if !isServicePrincipalSection(sec) {
			nonSP = append(nonSP, id)
		}
	}
	if len(nonSP) > 0 {
		return shortestProfileID(nonSP)
	}
	return shortestProfileID(all)
}

func groupHasExactName(sections []auth.DBXSection, want string) bool {
	return slices.ContainsFunc(sections, func(sec auth.DBXSection) bool {
		return strings.EqualFold(sec.Name, want)
	})
}

func registryMatchesCanonicalHost(reg *registry.Registry, canonical, host string) bool {
	if reg == nil {
		return false
	}
	for _, p := range reg.AllProfiles(route.ProviderDatabricks) {
		if strings.EqualFold(string(p.ID), canonical) && WorkspaceHost(p, auth.DBXSection{}) == host {
			return true
		}
	}
	return false
}

func isServicePrincipalSection(sec auth.DBXSection) bool {
	return strings.HasPrefix(strings.ToLower(sec.Name), "digitalbtd-") || inferSectionAuth(sec) == reach.AuthM2M
}

func shortestProfileID(ids []route.ProfileID) route.ProfileID {
	best := ids[0]
	for _, id := range ids[1:] {
		if len(id) < len(best) || (len(id) == len(best) && id < best) {
			best = id
		}
	}
	return best
}

func buildImportWorkspace(
	ctx context.Context, store *vault.Store, wsID route.ProfileID, g hostImportGroup, reg *registry.Registry,
) (ImportWorkspace, []pendingSeal) {
	existing, hasByID := findExistingWorkspace(reg, wsID, g.host)
	secNames := make([]string, 0, len(g.sections))
	hasOAuthSection := false
	for _, sec := range g.sections {
		secNames = append(secNames, sec.Name)
		if inferSectionAuth(sec) == reach.AuthOAuth {
			hasOAuthSection = true
		}
	}
	authSpec, clientID, refs, seals := mergeGroupCredentials(ctx, store, wsID, g.sections, existing)
	primaryAuth := selectPrimaryImportAuth(hasOAuthSection, authSpec)
	authSpec.Kind = string(primaryAuth)
	action := ActionAdd
	if hasByID {
		action = ActionUpdate
	}
	spec := registry.ProfileSpec{
		ID:            wsID,
		Provider:      route.ProviderDatabricks,
		Surface:       existing.Surface,
		Endpoint:      route.EndpointSpec{Host: g.host},
		AuthSpec:      authSpec,
		BaseURL:       g.host,
		WorkspaceHost: g.host,
		Auth:          primaryAuth,
		Billing:       meter.BillingAPI,
		Account:       existing.Account,
		Models:        slices.Clone(existing.Models),
		Disabled:      existing.Disabled,
	}
	return ImportWorkspace{
		Profile:    wsID,
		Host:       g.host,
		Sections:   secNames,
		ClientID:   clientID,
		SecretRefs: refs,
		Action:     action,
		Spec:       spec,
	}, seals
}

func findExistingWorkspace(
	reg *registry.Registry, wsID route.ProfileID, host string,
) (registry.ProfileSpec, bool) {
	if reg == nil {
		return registry.ProfileSpec{}, false
	}
	var hostMatch registry.ProfileSpec
	var foundHost bool
	for _, p := range reg.AllProfiles(route.ProviderDatabricks) {
		if p.ID == wsID {
			return p, true
		}
		if !foundHost && WorkspaceHost(p, auth.DBXSection{}) == host {
			hostMatch, foundHost = p, true
		}
	}
	return hostMatch, false
}

func mergeGroupCredentials(
	ctx context.Context, store *vault.Store, wsID route.ProfileID,
	sections []auth.DBXSection, existing registry.ProfileSpec,
) (route.AuthSpec, string, []string, []pendingSeal) {
	var spec route.AuthSpec
	var refs []string
	var seals []pendingSeal

	clientID, sourceSec, clientSecret := pickM2MSection(sections, existing)
	if clientID != "" {
		m2mName := registry.SecretName(route.ProviderDatabricks, wsID, suffixSecret)
		m2mRef := "@secret:" + m2mName
		spec.M2M = &route.M2MCredentialSpec{
			ClientID: clientID, ClientSecretRef: m2mRef, SourceSection: sourceSec,
			Disabled: existing.AuthSpec.M2M != nil && existing.AuthSpec.M2M.Disabled,
		}
		refs = append(refs, m2mRef)
		if clientSecret == "" {
			clientSecret = migrateStoredSecret(ctx, store, m2mName, legacySecretCandidates(sections, existing, suffixSecret))
		}
		if clientSecret != "" {
			seals = append(seals, pendingSeal{name: m2mName, value: clientSecret})
		}
	}

	u2m, u2mRef, u2mSeal := buildU2MCredential(ctx, store, wsID, sections, existing)
	spec.U2M = &u2m
	refs = append(refs, u2mRef)
	if u2mSeal.value != "" {
		seals = append(seals, u2mSeal)
	}

	if patSpec, patRef, patSeal := pickPATSection(ctx, store, wsID, sections, existing); patSpec != nil {
		spec.PAT = patSpec
		refs = append(refs, patRef)
		if patSeal.value != "" {
			seals = append(seals, patSeal)
		}
	}
	return spec, clientID, refs, seals
}

func buildU2MCredential(
	ctx context.Context, store *vault.Store, wsID route.ProfileID,
	sections []auth.DBXSection, existing registry.ProfileSpec,
) (route.U2MCredentialSpec, string, pendingSeal) {
	u2mName := registry.SecretName(route.ProviderDatabricks, wsID, "OAUTH")
	u2mRef := "@secret:" + u2mName
	u2m := route.U2MCredentialSpec{ClientID: "databricks-cli", SecretRef: u2mRef}
	if existing.AuthSpec.U2M != nil {
		u2m.ClientID = cmp.Or(strings.TrimSpace(existing.AuthSpec.U2M.ClientID), u2m.ClientID)
		u2m.GroupID = existing.AuthSpec.U2M.GroupID
		u2m.LoginHint = existing.AuthSpec.U2M.LoginHint
		u2m.BrowserProfile = existing.AuthSpec.U2M.BrowserProfile
		u2m.RedirectPort = existing.AuthSpec.U2M.RedirectPort
		u2m.Scopes = slices.Clone(existing.AuthSpec.U2M.Scopes)
		u2m.Disabled = existing.AuthSpec.U2M.Disabled
	}
	migrated := migrateStoredSecret(ctx, store, u2mName, legacySecretCandidates(sections, existing, "OAUTH"))
	return u2m, u2mRef, pendingSeal{name: u2mName, value: migrated}
}

func legacySecretCandidates(sections []auth.DBXSection, existing registry.ProfileSpec, suffix string) []string {
	var out []string
	switch suffix {
	case suffixSecret:
		if existing.AuthSpec.M2M != nil {
			out = append(out, existing.AuthSpec.M2M.ClientSecretRef)
		}
		out = append(out, existing.AuthSpec.ClientSecretRef, existing.ClientSecretName)
	case "OAUTH":
		if existing.AuthSpec.U2M != nil {
			out = append(out, existing.AuthSpec.U2M.SecretRef)
		}
		out = append(out, existing.AuthSpec.SecretRef, existing.SecretName)
	case "PAT":
		if existing.AuthSpec.PAT != nil {
			out = append(out, existing.AuthSpec.PAT.SecretRef)
		}
		out = append(out, existing.AuthSpec.SecretRef, existing.SecretName)
	}
	if existing.ID != "" {
		out = append(out, registry.SecretName(route.ProviderDatabricks, existing.ID, suffix))
	}
	for _, sec := range sections {
		if id := route.ProfileID(sec.Name); id.Valid() {
			out = append(out, registry.SecretName(route.ProviderDatabricks, id, suffix))
		}
	}
	return out
}

func migrateStoredSecret(ctx context.Context, store *vault.Store, dstName string, candidates []string) string {
	if store == nil || dstName == "" {
		return ""
	}
	if existingVal, err := store.GetSecret(ctx, dstName); err == nil && existingVal != "" {
		return ""
	}
	for _, raw := range candidates {
		name := cleanRefName(raw)
		if name == "" || name == dstName {
			continue
		}
		if val, err := store.GetSecret(ctx, name); err == nil && val != "" {
			return val
		}
	}
	return ""
}

func cleanRefName(ref string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "@secret:"))
}

func pickM2MSection(sections []auth.DBXSection, existing registry.ProfileSpec) (clientID, sourceSec, secret string) {
	for _, sec := range sections {
		id := strings.TrimSpace(sec.ClientID)
		if id == "" {
			continue
		}
		s := strings.TrimSpace(sec.ClientSecret)
		if clientID == "" || (secret == "" && s != "") {
			clientID, sourceSec, secret = id, sec.Name, s
		}
	}
	if clientID == "" && existing.AuthSpec.M2M != nil && strings.TrimSpace(existing.AuthSpec.M2M.ClientID) != "" {
		clientID = strings.TrimSpace(existing.AuthSpec.M2M.ClientID)
		sourceSec = strings.TrimSpace(existing.AuthSpec.M2M.SourceSection)
	}
	return clientID, sourceSec, secret
}

func pickPATSection(
	ctx context.Context, store *vault.Store, wsID route.ProfileID,
	sections []auth.DBXSection, existing registry.ProfileSpec,
) (*route.PATCredentialSpec, string, pendingSeal) {
	patName := registry.SecretName(route.ProviderDatabricks, wsID, "PAT")
	patRef := "@secret:" + patName
	disabled := existing.AuthSpec.PAT != nil && existing.AuthSpec.PAT.Disabled
	for _, sec := range sections {
		if tok := strings.TrimSpace(sec.Token); tok != "" {
			return &route.PATCredentialSpec{SecretRef: patRef, Disabled: disabled},
				patRef, pendingSeal{name: patName, value: tok}
		}
	}
	if existing.AuthSpec.PAT != nil && strings.TrimSpace(existing.AuthSpec.PAT.SecretRef) != "" {
		if migrated := migrateStoredSecret(ctx, store, patName, legacySecretCandidates(sections, existing, "PAT")); migrated != "" {
			return &route.PATCredentialSpec{SecretRef: patRef, Disabled: disabled},
				patRef, pendingSeal{name: patName, value: migrated}
		}
		cp := existing.AuthSpec.PAT.Clone()
		if !strings.HasPrefix(cp.SecretRef, "@secret:") {
			cp.SecretRef = "@secret:" + strings.TrimSpace(cp.SecretRef)
		}
		return &cp, cp.SecretRef, pendingSeal{}
	}
	return nil, "", pendingSeal{}
}

func selectPrimaryImportAuth(hasOAuthSection bool, spec route.AuthSpec) reach.AuthKind {
	switch {
	case hasOAuthSection:
		return reach.AuthOAuth
	case spec.M2M != nil:
		return reach.AuthM2M
	case spec.PAT != nil:
		return reach.AuthPAT
	default:
		return reach.AuthOAuth
	}
}

func planWorkspaceOverlay(
	store *vault.Store, reg *registry.Registry, workspaces []ImportWorkspace,
) ([]byte, map[route.ProfileID]registry.ProfileSpec, []route.ProfileID, error) {
	rows, err := loadOverlayRows(store)
	if err != nil {
		return nil, nil, nil, err
	}
	importedIDs, importedHosts, absorbedIDs := indexImportTargets(workspaces)
	purgedSet := map[route.ProfileID]bool{}
	retained := rewriteDatabricksOverlay(rows, workspaces, importedIDs, importedHosts, absorbedIDs, purgedSet)
	collectRegistryPurgedProfiles(reg, importedIDs, importedHosts, absorbedIDs, purgedSet)
	doc, err := registry.MarshalOverlay(rows)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("databricks: encode providers overlay: %w", err)
	}
	return doc, retained, slices.Sorted(maps.Keys(purgedSet)), nil
}

func loadOverlayRows(store *vault.Store) (map[route.ProviderID]registry.ProviderSpec, error) {
	var raw []byte
	if store != nil {
		var err error
		if raw, _, err = store.GetOverlay(registry.OverlayName); err != nil {
			return nil, fmt.Errorf("databricks: read providers overlay: %w", err)
		}
	}
	rows, err := registry.ParseOverlay(raw)
	if err != nil {
		return nil, fmt.Errorf("databricks: decode providers overlay: %w", err)
	}
	return rows, nil
}

func rewriteDatabricksOverlay(
	rows map[route.ProviderID]registry.ProviderSpec,
	workspaces []ImportWorkspace,
	importedIDs map[route.ProfileID]bool,
	importedHosts map[string]bool,
	absorbedIDs map[route.ProfileID]bool,
	purgedSet map[route.ProfileID]bool,
) map[route.ProfileID]registry.ProfileSpec {
	row, ok := rows[route.ProviderDatabricks]
	if !ok {
		row = registry.ProviderSpec{ID: route.ProviderDatabricks}
	}
	profiles := maps.Clone(row.Profiles)
	if profiles == nil {
		profiles = make(map[route.ProfileID]registry.ProfileSpec, len(workspaces))
	}
	for id, prof := range profiles {
		if shouldPurgeProfile(id, prof, importedIDs, importedHosts, absorbedIDs) {
			delete(profiles, id)
			purgedSet[id] = true
		}
	}
	for _, ws := range workspaces {
		profiles[ws.Profile] = ws.Spec
	}
	row.Profiles = profiles
	rows[route.ProviderDatabricks] = row
	if gwRow, hasGW := rows[route.ProviderAIGateway]; hasGW && len(workspaces) > 0 {
		gwProfs := maps.Clone(gwRow.Profiles)
		for id, prof := range gwProfs {
			if shouldPurgeProfile(id, prof, importedIDs, importedHosts, absorbedIDs) {
				delete(gwProfs, id)
				purgedSet[id] = true
			}
		}
		if len(gwProfs) == 0 {
			delete(rows, route.ProviderAIGateway)
		} else {
			gwRow.Profiles = gwProfs
			rows[route.ProviderAIGateway] = gwRow
		}
	}
	return maps.Clone(profiles)
}

func indexImportTargets(
	workspaces []ImportWorkspace,
) (map[route.ProfileID]bool, map[string]bool, map[route.ProfileID]bool) {
	importedIDs := make(map[route.ProfileID]bool, len(workspaces))
	importedHosts := make(map[string]bool, len(workspaces))
	absorbedIDs := map[route.ProfileID]bool{}
	for _, ws := range workspaces {
		importedIDs[ws.Profile] = true
		importedHosts[ws.Host] = true
		for _, sec := range ws.Sections {
			if id := route.ProfileID(sec); id != ws.Profile {
				absorbedIDs[id] = true
			}
		}
	}
	return importedIDs, importedHosts, absorbedIDs
}

func shouldPurgeProfile(
	id route.ProfileID, prof registry.ProfileSpec,
	importedIDs map[route.ProfileID]bool, importedHosts map[string]bool, absorbedIDs map[route.ProfileID]bool,
) bool {
	if len(importedIDs) == 0 || importedIDs[id] {
		return false
	}
	if absorbedIDs[id] {
		return true
	}
	host := WorkspaceHost(prof, auth.DBXSection{})
	if strings.HasPrefix(strings.ToLower(string(id)), registry.AIGatewayProfilePrefix) {
		src, ok := registry.AIGatewaySourceProfile(id)
		return (ok && importedIDs[src]) || (host != "" && importedHosts[host])
	}
	return host != "" && importedHosts[host]
}

func collectRegistryPurgedProfiles(
	reg *registry.Registry, importedIDs map[route.ProfileID]bool,
	importedHosts map[string]bool, absorbedIDs map[route.ProfileID]bool, purgedSet map[route.ProfileID]bool,
) {
	if reg == nil || len(importedIDs) == 0 {
		return
	}
	for _, prof := range reg.AllProfiles(route.ProviderDatabricks) {
		if shouldPurgeProfile(prof.ID, prof, importedIDs, importedHosts, absorbedIDs) {
			purgedSet[prof.ID] = true
		}
	}
	for _, prof := range reg.AllProfiles(route.ProviderAIGateway) {
		if shouldPurgeProfile(prof.ID, prof, importedIDs, importedHosts, absorbedIDs) {
			purgedSet[prof.ID] = true
		}
	}
}

func collectObsoleteSecrets(
	store *vault.Store, workspaces []ImportWorkspace,
	retained map[route.ProfileID]registry.ProfileSpec, purgedProfiles []route.ProfileID,
) ([]string, error) {
	if store == nil || len(workspaces) == 0 {
		return nil, nil
	}
	names, err := store.ListSecrets()
	if err != nil {
		return nil, fmt.Errorf("databricks: list vault secrets: %w", err)
	}
	keep := activeWorkspaceSecrets(retained)
	prefixes := absorbedSecretPrefixes(workspaces, retained, purgedProfiles)
	var obsolete []string
	for _, name := range names {
		if !keep[name] && hasAnyPrefix(name, prefixes) {
			obsolete = append(obsolete, name)
		}
	}
	slices.Sort(obsolete)
	return obsolete, nil
}

func activeWorkspaceSecrets(retained map[route.ProfileID]registry.ProfileSpec) map[string]bool {
	keep := make(map[string]bool, len(retained)*6)
	addRef := func(ref string) {
		if name := cleanRefName(ref); name != "" {
			keep[name] = true
		}
	}
	for id, prof := range retained {
		for _, suffix := range []string{suffixSecret, suffixAccess, suffixClientID, "OAUTH", "PAT"} {
			keep[registry.SecretName(route.ProviderDatabricks, id, suffix)] = true
		}
		addRef(prof.SecretName)
		addRef(prof.ClientSecretName)
		addRef(prof.AuthSpec.SecretRef)
		addRef(prof.AuthSpec.ClientIDRef)
		addRef(prof.AuthSpec.ClientSecretRef)
		if prof.AuthSpec.M2M != nil {
			addRef(prof.AuthSpec.M2M.ClientSecretRef)
		}
		if prof.AuthSpec.U2M != nil {
			addRef(prof.AuthSpec.U2M.SecretRef)
		}
		if prof.AuthSpec.PAT != nil {
			addRef(prof.AuthSpec.PAT.SecretRef)
		}
	}
	return keep
}

func absorbedSecretPrefixes(
	workspaces []ImportWorkspace,
	retained map[route.ProfileID]registry.ProfileSpec,
	purgedProfiles []route.ProfileID,
) []string {
	seen := map[string]bool{}
	addDBX := func(id route.ProfileID) {
		if _, kept := retained[id]; id == "" || kept ||
			strings.HasPrefix(strings.ToLower(string(id)), registry.AIGatewayProfilePrefix) {
			return
		}
		prefix := strings.TrimSuffix(registry.SecretName(route.ProviderDatabricks, id, "X"), "X")
		if prefix != "" && prefix != "DATABRICKS_" {
			seen[prefix] = true
		}
	}
	addGW := func(gwID route.ProfileID) {
		prefix := strings.TrimSuffix(registry.SecretName(route.ProviderAIGateway, gwID, "X"), "X")
		if prefix != "" && prefix != "AI_GATEWAY_" {
			seen[prefix] = true
		}
	}
	for _, ws := range workspaces {
		addGW(registry.AIGatewayProfileID(ws.Profile))
		for _, sec := range ws.Sections {
			if !strings.EqualFold(sec, string(ws.Profile)) {
				addDBX(route.ProfileID(sec))
			}
		}
	}
	for _, id := range purgedProfiles {
		if strings.HasPrefix(strings.ToLower(string(id)), registry.AIGatewayProfilePrefix) {
			addGW(id)
			continue
		}
		addDBX(id)
		addGW(registry.AIGatewayProfileID(id))
	}
	return slices.Sorted(maps.Keys(seen))
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func applyWorkspaceImport(
	ctx context.Context, store *vault.Store, doc []byte, seals []pendingSeal, purgedSecrets []string,
) error {
	for _, s := range seals {
		if err := store.SetSecret(ctx, s.name, s.value); err != nil {
			return fmt.Errorf("databricks: seal %s: %w", s.name, err)
		}
	}
	if err := store.SetOverlay(registry.OverlayName, doc); err != nil {
		return fmt.Errorf("databricks: write providers overlay: %w", err)
	}
	for _, name := range purgedSecrets {
		if err := store.DeleteSecret(ctx, name); err != nil && !errors.Is(err, vault.ErrNotFound) {
			return fmt.Errorf("databricks: purge obsolete secret %s: %w", name, err)
		}
	}
	return nil
}
