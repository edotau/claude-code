// Package launch builds the argv and environment of one interactive vendor CLI session from a resolved route.
package launch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

// Target is one launch; a zero Route means the vendor CLI runs on its own login.
type Target struct {
	Agent               route.AgentID
	Route               route.Resolved
	Model               string
	Effort              route.Effort
	Bin                 string
	Args                []string
	CapEnv              []string
	HarnessEnv          []string
	ScanGate            event.ScanGateMode
	VendorSettings      string
	CopilotFlags        []string
	CopilotDenyFlags    []string
	CodexFlags          []string
	CodexCatalog        string
	OpencodePermissions string
	OpencodeAuto        bool
	Cells               []reach.CellID
	Models              []string
	ModelNames          map[string]string
	SettingsSnapshot    string
	GUI                 string
	HostServer          bool
	Offload             route.Resolved
}

// Routed reports whether the launch runs on a resolved provider route rather than the vendor's own login.
func (t Target) Routed() bool { return t.Route.Provider != "" }

// HostDriven reports a launch whose host (a GUI window or a protocol client) picks the model, so no model flags go.
func (t Target) HostDriven() bool { return t.GUI != "" || t.HostServer }

// hostServers is the protocol-server subcommand an external host starts, for each agent that has one.
var hostServers = map[route.AgentID]string{
	route.AgentCodex: "app-server", route.AgentCopilot: "--acp", route.AgentGemini: "acp",
	route.AgentOpencode: "serve", route.AgentQwen: "--acp",
}

// HostServerArg names the agent's protocol-server subcommand; "" when it has none.
func HostServerArg(agent route.AgentID) string { return hostServers[agent] }

// HostRoute is one provider whose agents get a routed host entry point, bin/host/<provider>/<vendor bin>.
type HostRoute struct {
	Provider route.ProviderID
	Agents   []route.AgentID
}

// hostRoutes are the routed host entry points; each agent listed has a hostServers entry.
var hostRoutes = []HostRoute{
	{route.ProviderDatabricks, []route.AgentID{route.AgentCodex, route.AgentOpencode, route.AgentGemini}},
	{route.ProviderMagnitude, []route.AgentID{route.AgentQwen}},
}

// HostRoutes returns a copy of the routed host entry points install writes.
func HostRoutes() []HostRoute {
	out := make([]HostRoute, len(hostRoutes))
	for i, h := range hostRoutes {
		out[i] = HostRoute{Provider: h.Provider, Agents: slices.Clone(h.Agents)}
	}
	return out
}

// Access is how a routed child reaches its model: the proxy root or the upstream base, and its token.
type Access struct {
	BaseURL string
	Token   string
	SignIn  bool
}

// Plan is the exec input; Env carries values and must never be printed, Set and Unset carry names only.
type Plan struct {
	Label string
	Bin   string
	Argv  []string
	Env   []string
	Set   []string
	Unset []string
}

// Minter signs a proxy session token; *auth.SessionSigner satisfies it.
type Minter interface {
	Mint(claims auth.SessionClaims) (string, error)
}

// Acquirer returns a profile's upstream credential; *auth.Acquirer satisfies it.
type Acquirer interface {
	Acquire(ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec) (auth.Token, error)
}

// VendorBin names the binary each agent launches; gemini runs on agy, the Antigravity CLI.
func VendorBin(agent route.AgentID) string {
	if agent == route.AgentGemini {
		return "agy"
	}
	return string(agent)
}

// ownLogin names the sign-in a vendor CLI uses when no route is given.
var ownLogin = map[route.AgentID]string{
	route.AgentClaude: "claude.ai", route.AgentCodex: "chatgpt", route.AgentCopilot: "github",
	route.AgentGemini: "antigravity", route.AgentOpencode: "opencode", route.AgentQwen: "qwen",
}

// Label names the launch as "<agent> → <provider>·<profile>/<model>"; an own-login launch names its sign-in.
func Label(t Target) string {
	who := string(t.Agent)
	if t.GUI != "" {
		who = who + " (" + t.GUI + ")"
	}
	if !t.Routed() {
		model := t.Model
		if model == "" {
			model = "default"
		}
		return who + " → " + ownLogin[t.Agent] + "·own-login/" + model
	}
	r := t.Route
	if len(t.Cells) > 1 {
		return fmt.Sprintf("%s → %s/%s (%d profiles)", who, r.Provider, r.DisplayModel(), len(t.Cells))
	}
	return who + " → " + string(r.Provider) + "·" + string(r.Profile) + "/" + r.DisplayModel()
}

// Build returns the exec plan; parent is the launching process's environment.
func Build(t Target, a Access, parent []string) (Plan, error) {
	w, err := routeWiring(t, a, parent)
	if err != nil {
		return Plan{}, err
	}
	for _, kv := range t.CapEnv {
		name, value, _ := strings.Cut(kv, "=")
		w.vars = append(w.vars, envVar{name, value})
	}
	if t.SettingsSnapshot != "" {
		if t.GUI == "" {
			w.flags = append(w.flags, "--settings", t.SettingsSnapshot)
		}
		w.vars = append(w.vars, envVar{assets.SettingsEnv, t.SettingsSnapshot})
	}
	if t.ScanGate != "" {
		w.vars = append(w.vars, envVar{event.ScanGateEnv, string(t.ScanGate)})
		w.unset = append(w.unset, event.ScanGateAltEnv)
	}
	if len(t.CopilotDenyFlags) > 0 {
		if raw, err := json.Marshal(t.CopilotDenyFlags); err == nil {
			w.vars = append(w.vars, envVar{"CLAUDE_CODE_COPILOT_DENY_FLAGS", string(raw)})
		}
	}
	if t.CodexCatalog != "" {
		w.vars = append(w.vars, envVar{"CLAUDE_CODE_CODEX_MODEL_CATALOG", t.CodexCatalog})
	}
	w.vars = dedupEnvVars(prependHarnessEnv(t.HarnessEnv, parent, w.vars, w.unset))
	set := make([]string, len(w.vars))
	for i, v := range w.vars {
		set[i] = v.name
	}
	drop := make([]string, len(set)+len(w.unset))
	copy(drop, set)
	copy(drop[len(set):], w.unset)
	env := proc.ScrubEnv(parent, proc.EnvRules{DropNames: drop})
	for _, v := range w.vars {
		env = append(env, v.name+"="+v.value)
	}
	argv := make([]string, 0, 1+len(w.flags)+len(t.Args))
	argv = append(argv, t.Bin)
	argv = append(argv, w.flags...)
	argv = append(argv, t.Args...)
	slices.Sort(set)
	if !t.Routed() && t.Agent == route.AgentClaude && t.Model == "" {
		t.Model = envLookup(env, "ANTHROPIC_MODEL")
	}
	unset := slices.DeleteFunc(w.unset, func(name string) bool { return slices.Contains(set, name) })
	return Plan{Label: Label(t), Bin: t.Bin, Argv: argv, Env: env, Set: set, Unset: unset}, nil
}

// dedupEnvVars collapses duplicate names last-write-wins so child env never carries two values for one key.
func dedupEnvVars(vars []envVar) []envVar {
	if len(vars) < 2 {
		return vars
	}
	idx := make(map[string]int, len(vars))
	out := make([]envVar, 0, len(vars))
	for _, v := range vars {
		if pos, ok := idx[v.name]; ok {
			out[pos].value = v.value
			continue
		}
		idx[v.name] = len(out)
		out = append(out, v)
	}
	return out
}

// prependHarnessEnv adds default harness env vars that are unset in parent and untouched by route/CapEnv wiring.
func prependHarnessEnv(defaults, parent []string, routeVars []envVar, unset []string) []envVar {
	if len(defaults) == 0 {
		return routeVars
	}
	claimed := make(map[string]bool, len(routeVars)+len(unset))
	for _, v := range routeVars {
		claimed[v.name] = true
	}
	for _, name := range unset {
		claimed[name] = true
	}
	var head []envVar
	for _, kv := range defaults {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" || claimed[name] || envLookup(parent, name) != "" {
			continue
		}
		claimed[name] = true
		head = append(head, envVar{name, value})
	}
	return append(head, routeVars...)
}

// Sources are what Resolve draws on: the proxy root for proxied routes, the registry and credentials for direct ones.
type Sources struct {
	ProxyRoot string
	Dispatch  string
	Try       int
	Profiles  []route.ProfileID
	Offload   []route.ProfileID
	Failover  route.ProfileID
	Registry  *registry.Registry
	Minter    Minter
	Acquirer  Acquirer
}

// Resolve gives a routed launch its access: a minted session token through the proxy, else the profile's credential.
func Resolve(ctx context.Context, r route.Resolved, src Sources) (Access, error) {
	if r.ViaProxy {
		return mintAccess(r, src)
	}
	prov, prof, ok := src.Registry.Profile(r.Provider, r.Profile)
	if !ok {
		return Access{}, fmt.Errorf("launch: %s is not in the provider registry", r.Login)
	}
	prof = principalProfile(prov, prof, reach.AuthKind(r.PrincipalAuth()))
	tok, err := src.Acquirer.Acquire(ctx, prov, prof)
	if err != nil {
		return Access{}, fmt.Errorf("launch: credential for %s: %w", r.Login, err)
	}
	base, err := registry.Endpoint(r, prov, prof)
	if err != nil {
		return Access{}, fmt.Errorf("launch: %w", err)
	}
	return Access{BaseURL: base, Token: tok.Value, SignIn: prov.EffectiveAuth(prof).Kind == string(reach.AuthCLI)}, nil
}

// principalProfile selects the hop's AuthKind principal from prof, falling back to a clone stamped with kind.
func principalProfile(prov registry.ProviderSpec, prof registry.ProfileSpec, kind reach.AuthKind) registry.ProfileSpec {
	if kind == "" {
		return prof
	}
	for _, p := range prof.Principals(prov) {
		if p.Auth == kind {
			return p
		}
	}
	c := prof.Clone()
	c.Auth = kind
	c.AuthSpec.Kind = string(kind)
	return c
}

// mintAccess binds the token to this process; exec keeps the pid and start time, so the vendor CLI inherits it.
func mintAccess(r route.Resolved, src Sources) (Access, error) {
	if src.ProxyRoot == "" {
		return Access{}, errors.New("launch: the route goes through the proxy, but no proxy address is known")
	}
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		return Access{}, fmt.Errorf("launch: start time of pid %d: %w", pid, err)
	}
	profiles := src.Profiles
	if len(profiles) == 0 {
		profiles = []route.ProfileID{r.Profile}
	}
	claimed := profiles
	for _, p := range src.Offload {
		if !slices.Contains(claimed, p) {
			claimed = append(slices.Clone(claimed), p)
		}
	}
	token, err := src.Minter.Mint(auth.SessionClaims{
		Profiles: claimed, Failover: src.Failover, PID: pid, Start: start, Agent: r.Agent, Dispatch: src.Dispatch,
		Try: src.Try,
	})
	if err != nil {
		return Access{}, fmt.Errorf("launch: mint session token: %w", err)
	}
	var baseURL string
	if len(profiles) > 1 {
		baseURL = proxyRootURL(src.ProxyRoot)
		if r.Surface == route.SurfaceGateway {
			baseURL += "/g"
		}
	} else {
		baseURL = ProxyBaseForSurface(src.ProxyRoot, profiles[0], r.Surface)
	}
	return Access{BaseURL: baseURL, Token: token}, nil
}

func proxyRootURL(addr string) string {
	root := strings.TrimRight(addr, "/")
	if !strings.Contains(root, "://") {
		root = "http://" + root
	}
	return root
}

// ProxyBase is the loopback root with the /p/<profile> tag the daemon strips before routing.
func ProxyBase(addr string, profile route.ProfileID) string {
	return proxyRootURL(addr) + "/p/" + string(profile)
}

// ProxyBaseForSurface appends the /g surface tag to ProxyBase when surface is SurfaceGateway.
func ProxyBaseForSurface(addr string, profile route.ProfileID, surface route.Surface) string {
	base := ProxyBase(addr, profile)
	if surface == route.SurfaceGateway {
		return base + "/g"
	}
	return base
}

func joinIDs(ids []route.ProviderID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return strings.Join(parts, ", ")
}

// FindProfile locates a registry profile by name, under provider when one is given; a name under two providers errs.
func FindProfile(
	reg *registry.Registry, provider route.ProviderID, profile route.ProfileID,
) (route.ProviderID, error) {
	matches, names := profileMatches(reg, provider, profile)
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		known := "none"
		if len(names) > 0 {
			known = strings.Join(names, ", ")
		}
		return "", fmt.Errorf("unknown profile %q (registry profiles: %s)", profile, known)
	}
	return "", fmt.Errorf("profile %q is under %d providers (%s); name one with --provider",
		profile, len(matches), joinIDs(matches))
}

// profileMatches lists the enabled providers holding profile, and every provider·profile name for the error text.
func profileMatches(
	reg *registry.Registry, provider route.ProviderID, profile route.ProfileID,
) (matches []route.ProviderID, names []string) {
	for _, spec := range reg.AllProviders() {
		if spec.Disabled || (provider != "" && spec.ID != provider) {
			continue
		}
		if _, _, ok := reg.Profile(spec.ID, profile); ok {
			matches = append(matches, spec.ID)
			continue
		}
		profiles := reg.Accounts(spec.ID)
		for _, p := range profiles {
			names = append(names, string(spec.ID)+"·"+string(p.ID))
		}
	}
	return matches, names
}
