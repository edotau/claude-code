package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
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
	if profile != "" && !strings.EqualFold(profile, string(route.ProviderDatabricks)) {
		return []route.ProfileID{route.ProfileID(profile)}, nil
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(profile, string(route.ProviderDatabricks)) {
		spec, _ := reg.Provider(route.ProviderDatabricks)
		var out []route.ProfileID
		for _, p := range reg.DatabricksProfiles() {
			if !p.Disabled && !statusOnlyCLI(spec, p) {
				out = append(out, p.ID)
			}
		}
		if len(out) == 0 {
			return nil, errors.New("no enabled Databricks profiles in provider registry; pass --profile <P>")
		}
		return out, nil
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
	opts, err := buildDesktopGatewayOptions(ctx, profile, root, dryRun)
	if err != nil {
		return verb.FailRuntime(streams, "configure desktop", err)
	}
	if err := desktop.ConfigureGateway(opts, streams.Out); err != nil {
		return verb.FailRuntime(streams, "configure desktop", err)
	}
	return verb.ExitOK
}

func runDbxDesktopSession(ctx context.Context, profile string, streams verb.IO) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts, err := buildDesktopGatewayOptions(ctx, profile, "", false)
	if err != nil {
		return verb.FailRuntime(streams, "databricks --desktop", err)
	}
	if err := desktop.RunSession(ctx, opts, streams.Out); err != nil {
		return verb.FailRuntime(streams, "databricks --desktop", err)
	}
	return verb.ExitOK
}

func buildDesktopGatewayOptions(ctx context.Context, profile, root string, dryRun bool) (desktop.GatewayOptions, error) {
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
	prov, profiles, pooled, err := resolveDesktopProfiles(reg, profile)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	modelsList, err := desktopClaudeModelsForProfiles(prov, profiles, cat)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	targetProfile := string(profiles[0].ID)
	if pooled {
		targetProfile = string(route.ProviderDatabricks)
	}
	helperPath, helperArgs, err := desktop.HelperSpec(targetProfile)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	addr, err := desktopProxyAddr(ctx, dryRun)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	baseURL := launch.ProxyBase(addr, profiles[0].ID)
	if pooled {
		baseURL = proxyRootURL(addr)
	}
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

func proxyRootURL(addr string) string {
	root := strings.TrimRight(addr, "/")
	if !strings.Contains(root, "://") {
		root = "http://" + root
	}
	return root
}

func resolveDesktopProfiles(
	reg *registry.Registry, profile string,
) (registry.ProviderSpec, []registry.ProfileSpec, bool, error) {
	trimmed := strings.TrimSpace(profile)
	if trimmed == "" || strings.EqualFold(trimmed, string(route.ProviderDatabricks)) {
		prov, ok := reg.Provider(route.ProviderDatabricks)
		if !ok {
			return registry.ProviderSpec{}, nil, false,
				errors.New("no Databricks provider in registry; pass --profile <P>")
		}
		var active []registry.ProfileSpec
		for _, p := range reg.DatabricksProfiles() {
			if !p.Disabled && !statusOnlyCLI(prov, p) {
				active = append(active, p)
			}
		}
		if len(active) == 0 {
			return registry.ProviderSpec{}, nil, false,
				errors.New("no Databricks profile in registry; pass --profile <P>")
		}
		return prov, active, true, nil
	}
	prov, prof, err := resolveDesktopProfile(reg, trimmed)
	if err != nil {
		return registry.ProviderSpec{}, nil, false, err
	}
	return prov, []registry.ProfileSpec{prof}, false, nil
}

func resolveDesktopProfile(reg *registry.Registry, profile string) (registry.ProviderSpec, registry.ProfileSpec, error) {
	if profile == "" {
		dbxProfiles := reg.DatabricksProfiles()
		if len(dbxProfiles) == 0 {
			return registry.ProviderSpec{}, registry.ProfileSpec{},
				errors.New("no Databricks profile in registry; pass --profile <P>")
		}
		profile = string(dbxProfiles[0].ID)
	}
	provID, err := launch.FindProfile(reg, "", route.ProfileID(profile))
	if err != nil {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, err
	}
	prov, prof, ok := reg.Profile(provID, route.ProfileID(profile))
	if !ok {
		return registry.ProviderSpec{}, registry.ProfileSpec{}, fmt.Errorf("unknown profile %q", profile)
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
