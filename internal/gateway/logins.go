package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// loginProbeTimeout bounds the local credential lookup; key and PAT logins never reach the network.
const loginProbeTimeout = 5 * time.Second

type namedRoute struct {
	Where string
	Route route.Overlay
}

// Routes lists every route that names a provider, in document order: the front matter, then each stage.
func Routes(doc *skilldoc.Doc) []namedRoute {
	var out []namedRoute
	add := func(where string, r route.Overlay) {
		if r.Provider != "" {
			out = append(out, namedRoute{Where: where, Route: r})
		}
	}
	add("workflow route", doc.Front.Route)
	var walk func(stages []skilldoc.Stage)
	walk = func(stages []skilldoc.Stage) {
		for _, st := range stages {
			add("stage "+st.Key, st.Route)
			walk(st.Steps)
		}
	}
	walk(doc.Stages)
	return out
}

// RouteLoginProblem answers "" when any candidate profile of the route can serve a call.
func RouteLoginProblem(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer,
	logins map[route.LoginID]reach.LoginState, r route.Overlay,
) string {
	spec, ok := reg.Provider(r.Provider)
	if !ok {
		return "provider is not in the registry"
	}
	var profiles []registry.ProfileSpec
	if r.Profile != "" {
		_, prof, found := reg.Profile(r.Provider, r.Profile)
		if !found {
			return "profile is not in the registry"
		}
		profiles = []registry.ProfileSpec{prof}
	} else {
		profiles = reg.Accounts(r.Provider)
	}
	var why string
	for _, prof := range profiles {
		if spec.Disabled || prof.Disabled {
			why = cmp.Or(why, "login is disabled") // a disabled login is no usable candidate, whatever its auth mode
			continue
		}
		if why = profileLoginProblem(ctx, acq, logins, spec, prof); why == "" {
			return ""
		}
	}
	return why
}

func profileLoginProblem(
	ctx context.Context, acq *auth.Acquirer, logins map[route.LoginID]reach.LoginState,
	spec registry.ProviderSpec, prof registry.ProfileSpec,
) string {
	login := spec.ID.Login(prof.ID)
	if st, known := logins[login]; known && st.Condemns(time.Now()) {
		return "recorded health " + string(st.Health)
	}
	if noStoredCredential(ctx, acq, spec, prof) {
		return "no credential stored"
	}
	return ""
}

// noStoredCredential reports a key or PAT login with no value in the vault or environment; other kinds are not probed.
func noStoredCredential(
	ctx context.Context, acq *auth.Acquirer, spec registry.ProviderSpec, prof registry.ProfileSpec,
) bool {
	eff := spec.EffectiveAuth(prof)
	kind := reach.AuthKind(cmp.Or(eff.Kind, string(prof.Auth), string(spec.Auth)))
	if (kind != reach.AuthKey && kind != reach.AuthPAT) || len(eff.AuthCommand) > 0 {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, loginProbeTimeout)
	defer cancel()
	_, err := acq.Acquire(pctx, spec, prof)
	return errors.Is(err, auth.ErrNoCredential)
}

// markUnconfigured sets key and PAT logins with no stored value to unconfigured, in memory, so a plan leaves them out.
// Uses the cached overlay snapshot's secret name index so planning never reopens the vault or decrypts secrets.
func markUnconfigured(
	ctx context.Context, vaultPath string, reg *registry.Registry, logins map[route.LoginID]reach.LoginState,
) error {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return fmt.Errorf("read stored credentials: %w", err)
	}
	if !snap.hasVault {
		return nil // no vault file yet: each login keeps the health its state file records
	}
	for _, spec := range reg.AllProviders() {
		for _, prof := range reg.Accounts(spec.ID) {
			if hasStaticCredential(snap.secretNames, spec, prof) {
				continue
			}
			login := spec.ID.Login(prof.ID)
			st := logins[login]
			st.Login, st.Provider, st.Profile, st.Health = login, spec.ID, prof.ID, reach.HealthUnconfigured
			logins[login] = st
		}
	}
	return nil
}

// hasStaticCredential reports true for non-key/PAT logins, auth-command logins, or logins with a named vault/env key.
func hasStaticCredential(secretNames map[string]bool, spec registry.ProviderSpec, prof registry.ProfileSpec) bool {
	eff := spec.EffectiveAuth(prof)
	kind := reach.AuthKind(cmp.Or(eff.Kind, string(prof.Auth), string(spec.Auth)))
	if (kind != reach.AuthKey && kind != reach.AuthPAT) || len(eff.AuthCommand) > 0 {
		return true
	}
	candidates := []string{
		eff.SecretRef,
		prof.SecretName,
		registry.SecretName(prof.Provider, prof.ID, strings.ToUpper(string(kind))),
	}
	for _, name := range candidates {
		if name != "" && (secretNames[name] || os.Getenv(name) != "") {
			return true
		}
	}
	return false
}

// ReadOnlyNotes names each read_only stage that uses a capability able to write (D9); it informs and never stops a run.
func ReadOnlyNotes(doc *skilldoc.Doc, set capability.Set) []string {
	var notes []string
	var walk func(stages []skilldoc.Stage)
	walk = func(stages []skilldoc.Stage) {
		for _, st := range stages {
			for _, id := range st.Uses {
				if c, ok := set.ByID(id); ok && st.ReadOnly && canWrite(c) {
					notes = append(notes, fmt.Sprintf("stage %s is read_only but uses %s, which can write", st.Key, id))
				}
			}
			walk(st.Steps)
		}
	}
	walk(doc.Stages)
	return notes
}

// canWrite reports a declared write or exec effect on the capability or on any of its tools.
func canWrite(c capability.Capability) bool {
	writes := func(a capability.Access) bool { return a == capability.AccessWrite || a == capability.AccessExec }
	return writes(c.Access) || slices.ContainsFunc(c.Tools, func(t capability.ToolSpec) bool { return writes(t.Access) })
}

// subscriptionBilled reports a profile billed as a subscription; batch calls never widen onto one.
func subscriptionBilled(prof registry.ProfileSpec) bool {
	return prof.Billing == meter.BillingSubscription
}

// ResolveOverlay resolves a workflow stage route overlay into its first reachable hop.
func ResolveOverlay(ctx context.Context, overlay route.Overlay) (route.Resolved, error) {
	agent := string(overlay.Agent)
	if agent == "" {
		agent = string(route.AgentClaude)
	}
	rf := ResolveFlags{
		Provider: string(overlay.Provider),
		Profile:  string(overlay.Profile),
		Model:    string(overlay.Model),
		Runner:   string(overlay.Runner),
		Tier:     string(overlay.Tier),
		Effort:   string(overlay.Effort),
		Pool:     string(overlay.Pool),
		Fallback: string(overlay.Fallback),
		Direct:   overlay.Direct,
		Task:     "workflow stage",
	}
	in, err := LoadPickInput(ctx, agent, WithProfileProvider(ctx, rf))
	if err != nil {
		return route.Resolved{}, err
	}
	plan, err := pick.Plan(in)
	if err != nil || len(plan.Hops) == 0 {
		reason := plan.Reason
		if reason == "" {
			reason = "no hop"
		}
		return route.Resolved{}, fmt.Errorf("no route: %s", reason)
	}
	return plan.Hops[0].Route, nil
}

// DeadLoginNotes names each provider and profile the workflow routes to that has no usable login. It only informs:
// runtime preflight still decides, so a mark that has since healed never stops a pipeline here.
func DeadLoginNotes(ctx context.Context, doc *skilldoc.Doc) []string {
	routes := Routes(doc)
	if len(routes) == 0 {
		return nil
	}
	store, _ := OpenVaultStore(ctx, "")
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil
	}
	logins, _ := inventory.NewStateStore(filepath.Join(paths.StateDir(), "providers", "login-state.json")).Load()
	acq := auth.NewAcquirer(store, nil)
	var notes []string
	seen := map[string]bool{}
	for _, nr := range routes {
		key := string(nr.Route.Provider)
		if nr.Route.Profile != "" {
			key += "/" + string(nr.Route.Profile)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if why := RouteLoginProblem(ctx, reg, acq, logins, nr.Route); why != "" {
			notes = append(notes, fmt.Sprintf("%s names %s, which has no usable login: %s", nr.Where, key, why))
		}
	}
	return notes
}

// ReadOnlyNotesFor names each read_only stage that uses a capability able to write; no capability set means no note.
func ReadOnlyNotesFor(ctx context.Context, doc *skilldoc.Doc) []string {
	set, err := LoadCapabilities(ctx)
	if err != nil {
		return nil
	}
	return ReadOnlyNotes(doc, set)
}
