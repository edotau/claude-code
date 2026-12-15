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
	Model               string             // own-login model as typed; routed launches use Route.Model
	Effort              route.Effort       // own-login effort override; routed launches use Route.Effort
	Bin                 string             // vendor binary path or bare name
	Args                []string           // passed through to the vendor CLI after the plan's own flags
	CapEnv              []string           // NAME=value pairs from CapEnv; values are secrets and are never printed
	HarnessEnv          []string           // NAME=value defaults from vault env + settings.json; parent overrides win
	ScanGate            event.ScanGateMode // optional per-launch SCAN_GATE override (auto|on|strict|off)
	VendorSettings      string             // settings JSON: agy --settings, or OPENCODE_CLI_CONFIG_CONTENT; a caller's own wins
	CopilotFlags        []string           // session permission flags (--deny-tool, --allow-tool) for interactive copilot
	CopilotDenyFlags    []string           // deny-only flags sent as CLAUDE_CODE_COPILOT_DENY_FLAGS to headless copilot
	CodexFlags          []string           // session -c/-a/-s flags from settings.json and SCAN_GATE policy propagation
	CodexCatalog        string             // verified model_catalog_json path propagated to headless codex dispatches
	OpencodePermissions string             // serialized JSON array merged into OPENCODE_CONFIG_CONTENT permissions
	OpencodeAuto        bool               // stamps OPENCODE_AUTO_APPROVE=1 when --auto or bypassPermissions is active
	Cells               []reach.CellID     // the verified cells the session's proxy credential admits; one per profile
	Models              []string           // verified model ids gemini and opencode are handed beside Route.Model; nil lists only it
	SettingsSnapshot    string             // claude: frozen settings file passed as --settings and named by assets.SettingsEnv
	GUI                 string             // claude/gemini/codex: "ide", "vscode", "desktop", or "ghostty"; empty for CLI
}

// Routed reports whether the launch runs on a resolved provider route rather than the vendor's own login.
func (t Target) Routed() bool { return t.Route.Provider != "" }

// Access is how a routed child reaches its model: the proxy root or the upstream base, and its token.
type Access struct {
	BaseURL string
	Token   string // secret: a cct_ session token or the upstream credential; never printed
	SignIn  bool   // the route is the vendor CLI's own sign-in; Token is its stored headless token, or empty
}

// Plan is the exec input; Env carries values and must never be printed, Set and Unset carry names only.
type Plan struct {
	Label string
	Bin   string
	Argv  []string // Argv[0] is Bin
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
	route.AgentGemini: "antigravity", route.AgentOpencode: "opencode",
}

// Label is "<agent> → <provider>·<profile>/<model>", or "<agent> → <provider>/<model> (<n> profiles)" for a session
// admitting several; an own-login launch names its sign-in.
func Label(t Target) string {
	who := string(t.Agent)
	if t.GUI != "" {
		who = fmt.Sprintf("%s (%s)", t.Agent, t.GUI)
	}
	if !t.Routed() {
		model := t.Model
		if model == "" {
			model = "default"
		}
		return fmt.Sprintf("%s → %s·own-login/%s", who, ownLogin[t.Agent], model)
	}
	r := t.Route
	if len(t.Cells) > 1 {
		return fmt.Sprintf("%s → %s/%s (%d profiles)", who, r.Provider, r.DisplayModel(), len(t.Cells))
	}
	return fmt.Sprintf("%s → %s·%s/%s", who, r.Provider, r.Profile, r.DisplayModel())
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
		w.vars = append(w.vars, envVar{assets.SettingsEnv, t.SettingsSnapshot}) // replaces a parent session's snapshot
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
	set := make([]string, 0, len(w.vars))
	for _, v := range w.vars {
		set = append(set, v.name)
	}
	env := proc.ScrubEnv(parent, proc.EnvRules{DropNames: append(slices.Clone(set), w.unset...)})
	for _, v := range w.vars {
		env = append(env, v.name+"="+v.value)
	}
	argv := append([]string{t.Bin}, w.flags...)
	argv = append(argv, t.Args...)
	slices.Sort(set)
	if model := envLookup(env, "ANTHROPIC_MODEL"); !t.Routed() && t.Agent == route.AgentClaude && t.Model == "" {
		t.Model = model // the label names the model the launch runs on: the default, or the caller's own
	}
	return Plan{Label: Label(t), Bin: t.Bin, Argv: argv, Env: env, Set: set, Unset: w.unset}, nil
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
	Dispatch  string // the dispatch id the proxy stamps on every ledger row of this token; empty for a plain launch
	Try       int    // the dispatch's 1-based try, stamped beside Dispatch; 0 for a plain launch
	// Profiles overrides the token's admitted profiles when an unpinned multi-profile session rotates across logins.
	Profiles []route.ProfileID
	// Failover is the one profile the session may fall to when its own login is limited; empty for a named route.
	Failover route.ProfileID
	Registry *registry.Registry
	Minter   Minter
	Acquirer Acquirer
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
	token, err := src.Minter.Mint(auth.SessionClaims{
		Profiles: profiles, Failover: src.Failover, PID: pid, Start: start, Agent: r.Agent, Dispatch: src.Dispatch,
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
	root := strings.TrimRight(addr, "/")
	if !strings.Contains(root, "://") {
		root = "http://" + root
	}
	return root + "/p/" + string(profile)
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
