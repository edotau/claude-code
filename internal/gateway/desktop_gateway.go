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
	prov, prof, err := resolveDesktopProfile(reg, profile)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	modelsList, err := desktopClaudeModels(prov, prof, cat)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	helperPath, helperArgs, err := desktop.HelperSpec(string(prof.ID))
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	addr, err := desktopProxyAddr(ctx, dryRun)
	if err != nil {
		return desktop.GatewayOptions{}, err
	}
	return desktop.GatewayOptions{
		Root:       root,
		BaseURL:    launch.ProxyBase(addr, prof.ID),
		Profile:    string(prof.ID),
		HelperPath: helperPath,
		HelperArgs: helperArgs,
		Models:     modelsList,
		Headers:    map[string]string{"X-Claude-Code-Agent": "desktop"},
		DryRun:     dryRun,
	}, nil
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
	if prov.Auth == reach.AuthCLI {
		return registry.ProviderSpec{}, registry.ProfileSpec{},
			fmt.Errorf("profile %s uses a CLI login; select an API profile", prof.ID)
	}
	return prov, prof, nil
}

func desktopClaudeModels(prov registry.ProviderSpec, prof registry.ProfileSpec, cat *models.Catalog) ([]desktop.Model, error) {
	cache := dbxServedCache()
	login := prov.ID.Login(prof.ID)
	served, _, _ := cache.Get(string(login), time.Now().UTC())
	ids := modelsForProvider(prov, served, cat)
	verified := loadVerifiedCells(context.Background())
	var out []desktop.Model
	seen := map[route.ModelID]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		meta, ok := cat.Lookup(id)
		if (ok && meta.Family != "claude") || (!ok && !strings.HasPrefix(string(id), "claude-")) {
			continue
		}
		cell := reach.Cell{Provider: prov.ID, Profile: prof.ID, Group: reach.GroupServing, Model: id}
		if prov.ID == route.ProviderDatabricks && prof.Surface != route.SurfaceGateway && !verified[cell.ID()] {
			continue // Desktop is offered only what the proxy will route: a verified row for this profile
		}
		seen[id] = true
		out = append(out, desktop.Model{Name: string(id), LabelOverride: desktopModelLabel(string(id))})
	}
	slices.SortFunc(out, func(a, b desktop.Model) int { return strings.Compare(a.Name, b.Name) })
	if len(out) == 0 {
		return nil, fmt.Errorf("profile %s has no verified Claude model; run claude-code gateway models --discover", prof.ID)
	}
	return out, nil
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
