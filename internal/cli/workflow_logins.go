package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// loginProbeTimeout bounds the local credential lookup; key and PAT logins never reach the network.
const loginProbeTimeout = 5 * time.Second

type namedRoute struct {
	where string
	route route.Overlay
}

// workflowRoutes lists every route that names a provider, in document order: the front matter, then each stage.
func workflowRoutes(doc *skilldoc.Doc) []namedRoute {
	var out []namedRoute
	add := func(where string, r route.Overlay) {
		if r.Provider != "" {
			out = append(out, namedRoute{where: where, route: r})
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

// deadLoginNotes names each provider and profile the workflow routes to that has no usable login. It only informs:
// runtime preflight still decides, so a mark that has since healed never stops a pipeline here.
func deadLoginNotes(ctx context.Context, doc *skilldoc.Doc) []string {
	routes := workflowRoutes(doc)
	if len(routes) == 0 {
		return nil
	}
	store, _ := openVaultStore(ctx, "")
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	reg, err := loadProviderRegistry(store)
	if err != nil {
		return nil
	}
	logins, _ := inventory.NewStateStore(filepath.Join(paths.StateDir(), "providers", "login-state.json")).Load()
	acq := auth.NewAcquirer(store, nil)
	var notes []string
	seen := map[string]bool{}
	for _, nr := range routes {
		key := string(nr.route.Provider)
		if nr.route.Profile != "" {
			key += "/" + string(nr.route.Profile)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if why := routeLoginProblem(ctx, reg, acq, logins, nr.route); why != "" {
			notes = append(notes, fmt.Sprintf("%s names %s, which has no usable login: %s", nr.where, key, why))
		}
	}
	return notes
}

// routeLoginProblem answers "" when any candidate profile of the route can serve a call.
func routeLoginProblem(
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
	kind := cmp.Or(prof.Auth, spec.Auth)
	if (kind != reach.AuthKey && kind != reach.AuthPAT) || len(spec.AuthCommand) > 0 {
		return ""
	}
	pctx, cancel := context.WithTimeout(ctx, loginProbeTimeout)
	defer cancel()
	if _, err := acq.Acquire(pctx, spec, prof); errors.Is(err, auth.ErrNoCredential) {
		return "no credential stored"
	}
	return ""
}

// readOnlyNotes names each read_only stage that uses a capability able to write (D9); it informs and never stops a run.
func readOnlyNotes(doc *skilldoc.Doc, set capability.Set) []string {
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
