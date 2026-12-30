package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/vault"
)

// Acquire satisfies upstream.Credentials; minted tokens persist in the vault cache between calls.
func (v *lazyVault) Acquire(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (auth.Token, error) {
	return v.acq.Opening(v.open).Acquire(ctx, provider, profile)
}

// AcquireForAuth resolves one exact auth lane without mutating shared profile specs.
func (v *lazyVault) AcquireForAuth(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec, kind reach.AuthKind,
) (auth.Token, error) {
	return v.acq.Opening(v.open).AcquireForAuth(ctx, provider, profile, kind)
}

// Forget satisfies upstream.Forgetter: after a 401/403 the login's token and backoff drop so the replay mints once.
func (v *lazyVault) Forget(ctx context.Context, login route.LoginID) error {
	return v.acq.Opening(v.open).Cache().ForgetLogin(ctx, login)
}

// ForgetAuth drops only one principal's cached token and backoff on a shared workspace login.
func (v *lazyVault) ForgetAuth(ctx context.Context, login route.LoginID, kind reach.AuthKind) error {
	return v.acq.Opening(v.open).Cache().ForgetLoginAuth(ctx, login, kind)
}

// Prewarm refreshes active cached OAuth/M2M tokens expiring within window so hot proxy calls avoid refresh stalls.
func (v *lazyVault) Prewarm(ctx context.Context, reg *registry.Registry, window time.Duration) {
	cache := v.acq.Cache()
	for _, spec := range reg.AllProviders() {
		if spec.Disabled {
			continue
		}
		for _, prof := range reg.Accounts(spec.ID) {
			if prof.Disabled {
				continue
			}
			v.prewarmProfile(ctx, cache, spec, prof, window)
		}
	}
}

func (v *lazyVault) prewarmProfile(
	ctx context.Context, cache *auth.Cache, spec registry.ProviderSpec, prof registry.ProfileSpec, window time.Duration,
) {
	for _, principal := range prof.Principals(spec) {
		kind := reach.AuthKind(cmp.Or(string(principal.Auth), spec.EffectiveAuth(principal).Kind))
		if kind != reach.AuthM2M && kind != reach.AuthOAuth {
			continue
		}
		login := spec.ID.Login(principal.ID)
		if !cache.ExpiringWithinAuth(login, kind, window) {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_ = v.ForgetAuth(pctx, login, kind)
		_, _ = v.AcquireForAuth(pctx, spec, principal, kind)
		cancel()
	}
}

// profileMatchesAuthMode reports whether any runtime principal on prof satisfies mode.
func profileMatchesAuthMode(spec registry.ProviderSpec, prof registry.ProfileSpec, mode route.AuthMode) bool {
	if mode == "" {
		return true
	}
	for _, p := range prof.Principals(spec) {
		kind := cmp.Or(string(p.Auth), spec.EffectiveAuth(p).Kind)
		if mode.MatchesKind(kind) {
			return true
		}
	}
	return false
}

// principalForAuth selects the matching runtime principal clone for want, or falls back to prof.
func principalForAuth(spec registry.ProviderSpec, prof registry.ProfileSpec, want reach.AuthKind) registry.ProfileSpec {
	if want == "" {
		return prof
	}
	for _, p := range prof.Principals(spec) {
		kind := reach.AuthKind(cmp.Or(string(p.Auth), spec.EffectiveAuth(p).Kind))
		if kind == want {
			return p
		}
	}
	c := prof.Clone()
	c.Auth = want
	c.AuthSpec.Kind = string(want)
	return c
}

// expandDatabricksPrincipals stamps ReachEntry.Auth across each Databricks workspace's active runtime principals.
func expandDatabricksPrincipals(
	entries []reach.ReachEntry, reg *registry.Registry, snap *overlaySnapshot, filter inventoryFilter,
) []reach.ReachEntry {
	if reg == nil || len(entries) == 0 {
		return entries
	}
	spec, hasDBX := reg.Provider(route.ProviderDatabricks)
	if !hasDBX {
		return entries
	}
	var hasVault bool
	var secretNames map[string]bool
	if snap != nil {
		hasVault, secretNames = snap.hasVault, snap.secretNames
	}
	type profileAuths struct {
		kinds []reach.AuthKind
		ok    bool
	}
	byProfile := make(map[route.ProfileID]profileAuths, len(spec.Profiles))
	out := make([]reach.ReachEntry, 0, len(entries))
	for _, e := range entries {
		if e.Provider != route.ProviderDatabricks {
			out = append(out, e)
			continue
		}
		cached, seen := byProfile[e.Profile]
		if !seen {
			cached.kinds, cached.ok = activeDatabricksAuthKinds(spec, e.Profile, hasVault, secretNames, filter.auth)
			byProfile[e.Profile] = cached
		}
		if !cached.ok {
			out = append(out, e)
			continue
		}
		for _, kind := range cached.kinds {
			clone := e
			clone.Auth = kind
			out = append(out, clone)
		}
	}
	return out
}

func activeDatabricksAuthKinds(
	spec registry.ProviderSpec, profile route.ProfileID,
	hasVault bool, secretNames map[string]bool, askedAuth route.AuthMode,
) ([]reach.AuthKind, bool) {
	prof, ok := spec.Profiles[profile]
	if !ok {
		if len(spec.Profiles) == 0 && string(profile) == string(route.ProviderDatabricks) {
			prof = spec.SelfProfile()
		} else {
			return nil, false
		}
	}
	principals := activeDatabricksPrincipals(spec, prof, hasVault, secretNames, askedAuth)
	kinds := make([]reach.AuthKind, 0, len(principals))
	for _, p := range principals {
		kind := reach.AuthKind(cmp.Or(string(p.Auth), spec.EffectiveAuth(p).Kind))
		if askedAuth != "" && !askedAuth.MatchesKind(string(kind)) {
			continue
		}
		kinds = append(kinds, kind)
	}
	return kinds, true
}

func activeDatabricksPrincipals(
	spec registry.ProviderSpec, prof registry.ProfileSpec,
	hasVault bool, secretNames map[string]bool, askedAuth route.AuthMode,
) []registry.ProfileSpec {
	all := prof.Principals(spec)
	if len(all) <= 1 || !hasVault {
		return all
	}
	kept := make([]registry.ProfileSpec, 0, len(all))
	for _, p := range all {
		kind := cmp.Or(string(p.Auth), spec.EffectiveAuth(p).Kind)
		if (askedAuth != "" && askedAuth.MatchesKind(kind)) || principalHasSecret(spec, p, secretNames) {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return all[:1]
	}
	return kept
}

func principalHasSecret(spec registry.ProviderSpec, p registry.ProfileSpec, secretNames map[string]bool) bool {
	eff := spec.EffectiveAuth(p)
	kind := reach.AuthKind(cmp.Or(string(p.Auth), eff.Kind))
	var refs []string
	switch kind {
	case reach.AuthM2M:
		if eff.M2M != nil {
			refs = append(refs, eff.M2M.ClientSecretRef)
		}
		refs = append(refs, eff.ClientSecretRef, p.ClientSecretName, registry.SecretName(route.ProviderDatabricks, p.ID, "M2M"))
	case reach.AuthOAuth:
		if eff.U2M != nil {
			refs = append(refs, eff.U2M.SecretRef)
		}
		refs = append(refs, eff.SecretRef, p.SecretName, registry.SecretName(route.ProviderDatabricks, p.ID, "OAUTH"))
	case reach.AuthPAT:
		if eff.PAT != nil {
			refs = append(refs, eff.PAT.SecretRef)
		}
		refs = append(refs, eff.SecretRef, p.SecretName, registry.SecretName(route.ProviderDatabricks, p.ID, "PAT"))
	default:
		return true
	}
	for _, ref := range refs {
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "@secret:"))
		if name != "" && (secretNames[name] || os.Getenv(name) != "") {
			return true
		}
	}
	return false
}

func inferPickProvider(reg *registry.Registry, rf ResolveFlags) string {
	if rf.Provider != "" {
		return rf.Provider
	}
	if rf.Profile != "" {
		if prov, ok := findProfileProviderIn(reg, route.ProfileID(rf.Profile)); ok {
			return string(prov)
		}
	}
	if rf.Profile == "" && rf.Pool == "" && prefixProviderIn(reg, rf.Model) == route.ProviderAIGateway {
		return string(route.ProviderAIGateway)
	}
	return ""
}

// resolveProviderModelAlias maps a requested canonical or prefixed model to a provider's explicit alias (e.g. fable).
func resolveProviderModelAlias(reg *registry.Registry, cat *models.Catalog, rf ResolveFlags) string {
	if rf.Model == "" {
		return rf.Model
	}
	provID := route.ProviderID(rf.Provider)
	if provID == "" {
		switch route.Pool(rf.Pool) {
		case route.PoolDatabricks:
			provID = route.ProviderDatabricks
		case route.PoolAIGateway:
			provID = route.ProviderAIGateway
		default:
			provID = prefixProviderIn(reg, rf.Model)
		}
	}
	if !provID.IsDatabricksWorkspace() {
		return rf.Model
	}
	spec, ok := reg.Provider(provID)
	if !ok && provID == route.ProviderAIGateway {
		spec, ok = reg.Provider(route.ProviderDatabricks)
	}
	if !ok {
		return rf.Model
	}
	plain := rf.Model
	if pre := spec.ModelNaming.Prefix(); pre != "" {
		plain = strings.TrimPrefix(plain, pre)
	}
	canon := route.ModelID(plain)
	if c, ok := cat.Canonical(plain); ok {
		canon = c
	}
	if mapped := spec.ResolveModel(canon); mapped != canon {
		return string(mapped)
	}
	if provID == route.ProviderAIGateway {
		if dbxSpec, ok := reg.Provider(route.ProviderDatabricks); ok {
			if mapped := dbxSpec.ResolveModel(canon); mapped != canon {
				return string(mapped)
			}
		}
	}
	return rf.Model
}

// leadPrincipal is the asked lead auth kind, else the user sign-in on WSL, whose own browser can renew it.
func leadPrincipal(asked reach.AuthKind) reach.AuthKind {
	if asked != "" {
		return asked
	}
	if host.IsWSL() {
		return reach.AuthOAuth
	}
	return reach.AuthM2M
}

// routingPrincipal reads only the routing overlay's principal key; "" when the overlay or the key is absent.
func routingPrincipal(store *vault.Store) reach.AuthKind {
	if store == nil {
		return ""
	}
	raw, ok, err := store.GetOverlay("routing")
	if err != nil || !ok {
		return ""
	}
	var doc struct {
		Principal reach.AuthKind `json:"principal"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return doc.Principal
}
