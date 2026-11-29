// profile.go — ApplyProfile, the one action every profile change goes through: it sets each agent's record.
package configure

import (
	"context"
	"fmt"
	"io"
	"time"

	agentpkg "github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/preflight"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
)

// ApplyProfile sets profile on each differing agent record in one vault update and returns the agents changed.
func ApplyProfile(agents []string, profile string) (changed []string, err error) {
	if err := ValidProfile(agents, profile); err != nil {
		return nil, err
	}
	rt := routeFor(profile)
	err = vault.UpdateAgentRecords(func(m map[string]vault.AgentRecord) {
		changed = nil
		for _, a := range agents {
			if profileKey(m[a].EffectiveRoute()) != profile {
				m[a] = WithProfile(m[a], rt, profile)
				changed = append(changed, a)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// routeFor is the route a profile name stores: the pool for "databricks", else its registry row's provider; zero when none.
func routeFor(profile string) route.Route {
	reg, err := providers.Load()
	if err != nil {
		return route.Route{}
	}
	return RouteIn(reg, profile)
}

// RouteIn is the route profile stores in reg; zero when reg has no provider for it.
func RouteIn(reg *providers.Registry, profile string) route.Route {
	if rt := providers.CompleteRoute(reg, route.Route{Profile: profile}); rt.Provider != "" {
		return rt
	}
	return route.Route{}
}

// WithProfile stores rt as r's route; a zero rt keeps a non-empty name as an unresolved profile.
func WithProfile(r vault.AgentRecord, rt route.Route, name string) vault.AgentRecord {
	r.Route = rt
	if rt.IsZero() {
		r.Route = route.Route{Profile: name}
	}
	return r
}

// withAccount sets r's copilot account route; "" clears only an account route.
func withAccount(r vault.AgentRecord, account string) vault.AgentRecord {
	switch {
	case account != "":
		return WithProfile(r, route.Route{Provider: "github", Account: account}, "")
	case r.Route.Account != "":
		r.Route = route.Route{}
	}
	return r
}

// profileKey is the profile name a route is pinned as: "databricks" for the pool, "" for an account route.
func profileKey(rt route.Route) string {
	switch {
	case rt.Account != "":
		return ""
	case rt.Provider == providers.GroupDatabricks && rt.Profile == route.AutoArm:
		return "databricks"
	}
	return rt.Profile
}

// ValidProfile rejects a profile some agent cannot run on, before any record is written; "" (off) always passes.
func ValidProfile(agents []string, profile string) error {
	if profile == "" {
		return nil
	}
	reg, err := providers.Load()
	if err != nil {
		return err
	}
	for _, a := range agents {
		if err := agentpkg.ValidAgentPin(reg, a, profile); err != nil {
			return err
		}
		if row := reg.Providers[profile]; row != nil && !agentpkg.VaultAgentIsClaude(a) && !agentpkg.CanServe(a, row) {
			return fmt.Errorf("%s cannot serve profile %q", a, profile)
		}
	}
	return nil
}

// PinLabel is the profile an agent's record is pinned as; an account route reads as its account.
func PinLabel(rec vault.AgentRecord) string {
	rt := rec.EffectiveRoute()
	if k := profileKey(rt); k != "" {
		return k
	}
	return rt.Account
}

// profileStatus is the one-line `<agent> profile` readout: the record's profile, identity and on/off state.
func profileStatus(agent string) string {
	line := agent + ": no profile set (launches use today's selection)"
	if v := profileKey(vault.GetAgentRecord(agent).EffectiveRoute()); v != "" {
		line = fmt.Sprintf("%s: profile %s", agent, v) + providers.IdentityNote(v)
	}
	if !agentpkg.VaultAgentIsClaude(agent) {
		state := agentpkg.AgentOn
		if !agentpkg.AgentActive(agent) {
			state = agentpkg.AgentOff
		} else if why := agentpkg.AgentUnbillable(agent); why != "" {
			state = agentpkg.AgentOff + ", " + why
		}
		line += " · " + state
	}
	return line
}

// KeyVerified live-probes a keyed provider; false when absent or not accepted.
func KeyVerified(p *providers.Provider) bool {
	if p == nil || !providers.CredentialPresent(p) {
		return false
	}
	status, _, _ := ProbeCached(KeyTarget{Provider: p})
	return status == providers.ProbeVerified
}

// AgentProfile is `<agent> profile`: clear the pin (own login), turn the agent off, show it, or set it.
func AgentProfile(w io.Writer, name, profile string, clear, off bool) error {
	if clear && off || (clear || off) && profile != "" {
		return fmt.Errorf("%s profile: --clear, --off and a profile name are mutually exclusive", name)
	}
	switch {
	case clear:
		return clearAgentProfile(w, name)
	case off:
		return turnAgentOff(w, name)
	case profile == "":
		fmt.Fprintln(w, profileStatus(name))
		return nil
	default:
		return setAgentProfile(context.Background(), w, name, profile)
	}
}

// clearAgentProfile resets name's pin to its own login.
func clearAgentProfile(w io.Writer, name string) error {
	if _, err := ApplyProfile([]string{name}, vault.OwnLoginProfiles[name]); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s: profile cleared (own login)\n", name)
	return nil
}

// turnAgentOff clears name's pin so the agent stays off; claude is always on.
func turnAgentOff(w io.Writer, name string) error {
	if agentpkg.VaultAgentIsClaude(name) {
		return fmt.Errorf("%s is always on", name)
	}
	if err := agentpkg.ValidAgentActive(name, agentpkg.AgentOff); err != nil {
		return err
	}
	if _, err := ApplyProfile([]string{name}, ""); err != nil {
		return err
	}
	fmt.Fprintf(w, "%s: %s\n", name, agentpkg.AgentOff)
	return nil
}

// setAgentProfile pins name to profile and prints what changed; copilot on a login-less github row gets a note.
func setAgentProfile(ctx context.Context, w io.Writer, name, profile string) error {
	reg, err := providers.Load()
	if err != nil {
		return err
	}
	if _, err := ApplyProfile([]string{name}, profile); err != nil {
		return fmt.Errorf("%w (see claude-code vault ls providers)", err)
	}
	if p := reg.Providers[profile]; name == "copilot" && p != nil && p.Provider == "github" && p.Login == "" {
		fmt.Fprintf(w, "copilot: %s has no login; billing follows copilot's own login, else a stored token, else gh's active account "+
			"(pick one in `claude-code configure agents --agent copilot`)\n", profile)
	}
	fmt.Fprintf(w, "%s: now on %s; relaunch `claude-code %s` to apply\n", name, profile, name)
	preflight.Warm(ctx, w, reg, time.Now())
	if name == "codex" {
		fmt.Fprintln(w, "plain codex: run `claude-code configure restore --agent all` to re-render config.toml")
	}
	return nil
}
