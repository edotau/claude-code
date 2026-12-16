package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/verb"
)

// routeAuthStatus is `claude auth status` on a harness route: the native keys a host reads, answered for the route.
type routeAuthStatus struct {
	LoggedIn    bool   `json:"loggedIn"`
	Available   bool   `json:"available"`
	AuthMethod  string `json:"authMethod"`
	APIProvider string `json:"apiProvider"`
	Provider    string `json:"provider,omitempty"`
	Profile     string `json:"profile,omitempty"`
	Login       string `json:"login,omitempty"`
	Model       string `json:"model,omitempty"`
	Error       string `json:"error,omitempty"`
}

// routeLoginProblem is "" when a route login holds a credential and is not marked signed out; a cooldown is fine.
func routeLoginProblem(ctx context.Context, lf launchFlags) string {
	store, _ := OpenVaultStore(ctx, lf.vaultPath)
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return err.Error()
	}
	logins, _ := inventory.NewStateStore(filepath.Join(paths.StateDir(), "providers", "login-state.json")).Load()
	return RouteLoginProblem(ctx, reg, auth.NewAcquirer(store, nil), logins, route.Overlay{Provider: lf.provider, Profile: lf.profile})
}

// isRoutedAuthStatus reports `auth status` asked of a launcher that names a provider or profile.
func isRoutedAuthStatus(lf launchFlags) bool {
	return len(lf.rest) >= 2 && lf.rest[0] == "auth" && lf.rest[1] == "status" && (lf.provider != "" || lf.profile != "")
}

// printRouteAuthStatus reports the route's sign-in, and whether a route resolves now, without starting a session.
func printRouteAuthStatus(ctx context.Context, lf launchFlags, streams verb.IO) int {
	target := newLaunchTarget(ctx, route.AgentClaude, lf)
	st := routeAuthStatus{AuthMethod: "harness", APIProvider: string(lf.provider), Error: routeLoginProblem(ctx, lf)}
	st.LoggedIn = st.Error == ""
	if err := populateLaunchRoute(ctx, route.AgentClaude, lf, &target); err != nil {
		st.Error = cmp.Or(st.Error, err.Error())
	} else {
		r := target.Route
		st.Available, st.APIProvider = true, string(r.Provider)
		st.Provider, st.Profile, st.Login, st.Model = string(r.Provider), string(r.Profile), string(r.Login), string(r.Model)
	}
	if slices.Contains(lf.rest[2:], "--text") {
		if st.LoggedIn {
			fmt.Fprintf(streams.Out, "Logged in through the harness on %s (available: %t) %s\n", st.APIProvider, st.Available, st.Model)
		} else {
			fmt.Fprintf(streams.Out, "Not logged in on %s: %s\n", st.APIProvider, st.Error)
		}
	} else {
		raw, _ := json.MarshalIndent(st, "", "  ")
		fmt.Fprintln(streams.Out, string(raw))
	}
	if !st.LoggedIn {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}
