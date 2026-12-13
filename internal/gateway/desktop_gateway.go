package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
	"github.com/edotau/claude-code/internal/verb"
)

const clientTokenTTL = 30 * time.Minute

// runGatewayClientToken mints a short-lived proxy cct_ token for Desktop's credential helper.
func runGatewayClientToken(ctx context.Context, name, profile, agentName string, secret bool, streams verb.IO) int {
	ag := route.AgentClaude
	if trimmed := strings.ToLower(strings.TrimSpace(agentName)); trimmed != "" {
		ag = route.AgentID(trimmed)
		if !ag.Valid() {
			fmt.Fprintf(streams.Err, "claude-code gateway proxy: invalid --agent %q\n", agentName)
			return verb.ExitUsage
		}
	}
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "gateway proxy", fmt.Errorf("open vault: %w", err))
	}
	defer func() { _ = store.Close() }()
	profiles, err := clientTokenProfiles(store, profile)
	if err != nil {
		return verb.FailRuntime(streams, "gateway proxy", err)
	}
	minter, err := proxyMinter(ctx, store)
	if err != nil {
		return verb.FailRuntime(streams, "gateway proxy", err)
	}
	exp := time.Now().Add(clientTokenTTL)
	tok, err := minter.Mint(auth.SessionClaims{
		Profiles:  profiles,
		ExpiresAt: exp.Unix(),
		Agent:     ag,
	})
	if err != nil {
		return verb.FailRuntime(streams, "gateway proxy", fmt.Errorf("mint client token: %w", err))
	}
	if secret {
		fmt.Fprintln(streams.Out, tok)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "client-token: %s  fingerprint=%s  profiles=%s  expires=%s\n",
		name, auth.Fingerprint(tok), joinProfileIDs(profiles), exp.Local().Format(time.RFC3339))
	return verb.ExitOK
}

func clientTokenProfiles(store *vault.Store, profile string) ([]route.ProfileID, error) {
	if profile != "" {
		return []route.ProfileID{route.ProfileID(profile)}, nil
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil, err
	}
	var out []route.ProfileID
	for _, spec := range reg.AllProviders() {
		if spec.Disabled {
			continue
		}
		for _, p := range reg.Accounts(spec.ID) {
			if !p.Disabled {
				out = append(out, p.ID)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no configured profiles in provider registry; pass --profile <P>")
	}
	return out, nil
}

func joinProfileIDs(ids []route.ProfileID) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return strings.Join(out, ",")
}

func RunConfigureDesktopGateway(ctx context.Context, profile, root string, revert, dryRun bool, streams verb.IO) int {
	if revert {
		opts := desktop.GatewayOptions{Root: root, Revert: true, DryRun: dryRun}
		if err := desktop.ConfigureGateway(opts, streams.Out); err != nil {
			return verb.FailRuntime(streams, "configure desktop", err)
		}
		return verb.ExitOK
	}
	opts, err := buildDesktopGatewayOptions(ctx, "", profile, root, dryRun)
	if err != nil {
		return verb.FailRuntime(streams, "configure desktop", err)
	}
	if err := desktop.ConfigureGateway(opts, streams.Out); err != nil {
		return verb.FailRuntime(streams, "configure desktop", err)
	}
	return verb.ExitOK
}

func buildDesktopGatewayOptions(
	ctx context.Context, provider route.ProviderID, profile, root string, dryRun bool,
) (desktop.GatewayOptions, error) {
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		store = nil
	} else {
		defer func() { _ = store.Close() }()
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	cat, err := LoadModelCatalog(store)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	prov, prof, err := resolveDesktopProfile(reg, provider, profile)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	modelsList, err := desktopClaudeModelsForProfiles(prov, []registry.ProfileSpec{prof}, cat)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	targetProfile := string(prof.ID)
	helperPath, helperArgs, err := desktop.HelperSpec(targetProfile)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	addr, err := desktopProxyAddr(ctx, dryRun)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	baseURL := launch.ProxyBase(addr, prof.ID)
	return desktop.GatewayOptions{
		Root:       root,
		BaseURL:    baseURL,
		Profile:    targetProfile,
		HelperPath: helperPath,
		HelperArgs: helperArgs,
		Models:     modelsList,
		Headers:    map[string]string{"X-Claude-Code-Agent": "desktop"},
		DryRun:     dryRun,
	}, nil
}

func resolveDesktopProfile(
	reg *registry.Registry, provider route.ProviderID, profile string,
) (registry.ProviderSpec, registry.ProfileSpec, error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, errors.New("Desktop requires a profile")
	}
	provID, err := launch.FindProfile(reg, provider, route.ProfileID(profile))
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	prov, prof, ok := reg.Profile(provID, route.ProfileID(profile))
	if !ok {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, fmt.Errorf("unknown profile %q", profile)
	}
	if prov.Disabled || prof.Disabled {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, fmt.Errorf("profile %q is disabled", profile)
	}
	if statusOnlyCLI(prov, prof) {
		return registry.ProviderSpec{}, registry.ProfileSpec{},
			fmt.Errorf("profile %s uses a CLI login; select an API profile", prof.ID)
	}
	return prov, prof, nil
}

func desktopClaudeModelsForProfiles(
	prov registry.ProviderSpec, profiles []registry.ProfileSpec, cat *models.Catalog,
) ([]desktop.Model, error) {
	cache, now := dbxServedCache(), time.Now().UTC()
	verified := loadVerifiedCells(context.Background())
	var out []desktop.Model
	seen := map[route.ModelID]bool{}
	for _, prof := range profiles {
		served, _, _ := cache.Get(string(prov.ID.Login(prof.ID)), now)
		for _, id := range modelsForProvider(prov, served, cat) {
			if seen[id] || !isDesktopClaudeModel(id, cat) {
				continue
			}
			if !desktopCellAdmitted(prov, prof, id, verified) {
				continue
			}
			seen[id] = true
			out = append(out, desktop.Model{Name: string(id), LabelOverride: desktopModelLabel(string(id))})
		}
	}
	if prov.ID == route.ProviderDatabricks {
		out = appendVerifiedDatabricksDesktopClaude(out, seen, profiles, cat)
	}
	slices.SortFunc(out, func(a, b desktop.Model) int { return strings.Compare(a.Name, b.Name) })
	if len(out) == 0 {
		return nil, fmt.Errorf("no verified Claude model across %s; run claude-code gateway models --discover",
			desktopProfileListLabel(profiles))
	}
	return out, nil
}

func isDesktopClaudeModel(id route.ModelID, cat *models.Catalog) bool {
	meta, ok := cat.Lookup(id)
	return (ok && meta.Family == "claude") || (!ok && strings.HasPrefix(string(id), "claude-"))
}

func desktopCellAdmitted(
	prov registry.ProviderSpec, prof registry.ProfileSpec, id route.ModelID, verified map[reach.CellID]bool,
) bool {
	if prov.ID != route.ProviderDatabricks || prof.Surface == route.SurfaceGateway {
		return true
	}
	srv := reach.Cell{Provider: prov.ID, Profile: prof.ID, Group: reach.GroupServing, Model: id}
	gw := reach.Cell{Provider: prov.ID, Profile: prof.ID, Group: reach.GroupGateway, Model: id}
	return verified[srv.ID()] || verified[gw.ID()]
}

func appendVerifiedDatabricksDesktopClaude(
	out []desktop.Model, seen map[route.ModelID]bool, profiles []registry.ProfileSpec, cat *models.Catalog,
) []desktop.Model {
	rows, err := verifiedRows(context.Background())
	if err != nil {
		return out
	}
	profIDs := make([]route.ProfileID, len(profiles))
	for i, p := range profiles {
		profIDs[i] = p.ID
	}
	for _, c := range rows.checks {
		cell := c.Cell
		if cell.Provider != route.ProviderDatabricks || !isDatabricksPoolGroup(cell.Group) ||
			!slices.Contains(profIDs, cell.Profile) || seen[cell.Model] || !isDesktopClaudeModel(cell.Model, cat) {
			continue
		}
		seen[cell.Model] = true
		out = append(out, desktop.Model{Name: string(cell.Model), LabelOverride: desktopModelLabel(string(cell.Model))})
	}
	return out
}

func desktopProfileListLabel(profiles []registry.ProfileSpec) string {
	names := make([]string, len(profiles))
	for i, p := range profiles {
		names[i] = string(p.ID)
	}
	return strings.Join(names, ",")
}

func desktopModelLabel(id string) string {
	words := strings.FieldsFunc(id, func(r rune) bool { return r == '-' || r == '_' })
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func desktopProxyAddr(ctx context.Context, dryRun bool) (string, error) {
	if !dryRun {
		return ensureProxy(ctx)
	}
	st, err := proxyController{}.lifecycle().Status(ctx)
	if err == nil && st.Healthy && st.Health != nil && st.Health.Addr != "" {
		return st.Health.Addr, nil
	}
	return DefaultProxyAddr, nil
}
