package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// PinnedProfile is agent name's vault-pinned registry profile; "" if unpinned or off, an error if the pin names no row.
func PinnedProfile(ctx context.Context, name string) (string, error) {
	pins, err := AgentPinsContext(ctx)
	if err != nil {
		return "", err
	}
	pin, ok := pins[name]
	if !ok || pin.Off || pin.Profile == "" {
		return "", nil
	}
	reg, err := providers.Load()
	if err != nil {
		return "", err
	}
	if err := ValidAgentPin(reg, name, pin.Profile); err != nil {
		return "", fmt.Errorf("pinned profile: %w", err)
	}
	if reg.Providers[pin.Profile] == nil {
		return "", nil // an own-login or PinIDs pin (opencode-go) launches on the agent's own plan
	}
	return pin.Profile, nil
}

// Configure returns extra env (KEY=VALUE) and leading argv that point the agent CLI at target.
func (s Schema) Configure(ctx context.Context, target providers.Target) (env, argv []string, err error) {
	return s.configure(ctx, target, nil)
}

// ConfigureHeadless is Configure's agent form with the per-run options each CLI can carry.
func (s Schema) ConfigureHeadless(ctx context.Context, target providers.Target, h Headless) (env, argv []string, err error) {
	if err := CheckPrompt(h); err != nil {
		return nil, nil, err
	}
	return s.configure(ctx, target, &h)
}

// configure resolves the route, then renders the settings on every route; a headless h renders in cliEngine.prepare.
func (s Schema) configure(ctx context.Context, t providers.Target, h *Headless) ([]string, []string, error) {
	env, argv, err := s.configureRoute(ctx, t, h)
	if err != nil || h != nil {
		return env, argv, err
	}
	// Route keys go last and shadow same-named launch.env entries, so a spec overlay can never redirect an agent.
	env, argv, _, _, err = s.Eng().RenderSettings(ctx, s.launchSettings(t, false), env, argv)
	return env, argv, err
}

// launchSettings is Settings for a launch that goes on anyway: a bad stored record is a notice, the built-ins apply.
func (s Schema) launchSettings(t providers.Target, headless bool) Settings {
	st, err := ResolveSettings(s.Name, RunOptions{}, t, headless)
	if err == nil {
		return st
	}
	if st.Agent == "" { // not even the built-in record loaded: nothing is applied
		fmt.Fprintf(NoticeOut, "claude-code: %s agent settings unreadable: %v; not applied\n", s.Name, err)
		return Settings{Agent: s.Name, Target: t, Headless: headless}
	}
	fmt.Fprintf(NoticeOut, "claude-code: %s stored agent settings not applied: %v; built-in defaults used\n", s.Name, err)
	return st
}

// RouteEnvLast is launchEnv minus any key the route env sets, then the route env: the route always wins.
func RouteEnvLast(launchEnv, env []string) []string {
	routeKeys := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		routeKeys[proc.EnvFold(k)] = true
	}
	var out []string
	for _, kv := range launchEnv {
		if k, _, _ := strings.Cut(kv, "="); !routeKeys[proc.EnvFold(k)] {
			out = append(out, kv)
		}
	}
	return append(out, env...)
}

// LaunchSpec is the agent's spec env and argv prefix for an own-login launch; a broken overlay never breaks it.
func (s Schema) LaunchSpec() (env, argv []string) {
	st := s.launchSettings(providers.Target{}, false)
	env, argv, _, _, _ = s.Eng().RenderSettings(context.Background(), st, nil, nil) // the default never errs
	return env, argv
}

func (s Schema) configureRoute(ctx context.Context, t providers.Target, h *Headless) ([]string, []string, error) {
	name := s.Name
	e, ok := driverFor(name)
	if !ok {
		return nil, nil, fmt.Errorf("unknown agent %q (%s)", name, strings.Join(Names(), "|"))
	}
	p := t.Provider
	if p == nil || t.Model == "" {
		return nil, nil, fmt.Errorf("%s: no provider/model resolved", name)
	}
	p, err := agentconfig.CommandProvider(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	t.Provider = p
	if p.Auth.Login != "" {
		return login(ctx, e, p, models.Strip1M(t.Model), h)
	}
	if len(s.CLI.Dialects) == 0 && GeminiWiredRow(p) { // a CLI with no dialect reaches a gateway or key row only here
		return e.Wire(ctx, WireRoute{Target: t, Provider: p}, h)
	}
	if ok, why := Serves(name, p, ""); !ok {
		return nil, nil, fmt.Errorf("%s: %s", name, why)
	}
	return s.configureWire(ctx, e, t, h)
}

func (s Schema) configureWire(ctx context.Context, e Driver, t providers.Target, h *Headless) ([]string, []string, error) {
	p := t.Provider
	dialect, base := s.firstRoute(p)
	model := p.WireModel(models.Strip1M(t.Model)) // idempotent: targets not built by ResolveAgent get the wire id too
	unit, err := RunUnit(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", s.Name, err)
	}
	ep, err := EndpointURL(s.scopedCtx(ctx), p, unit, dialect)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", s.Name, err)
	}
	cred := ep.Key
	if ep.Routed {
		p, base = s.routedProvider(ctx, p), ep.Base+s.CLI.RouterSuffix[dialect]
	} else if cred, err = credential(ctx, p); err != nil {
		return nil, nil, err
	} else if ep.Base != "" {
		base = ep.Base
	}
	return e.Wire(ctx, WireRoute{Target: t, Provider: p, Dialect: dialect, Base: base, Model: model, Cred: cred, Routed: ep.Routed}, h)
}

func (s Schema) firstRoute(p *providers.Provider) (string, string) {
	for _, d := range s.CLI.Dialects {
		if base, ok := p.Route(d); ok {
			return d, base
		}
	}
	return "", ""
}

func (s Schema) scopedCtx(ctx context.Context) context.Context {
	if s.CLI.ScopedProxy {
		return WithScopedProxy(ctx, s.Name)
	}
	return ctx
}

// Endpoint is where an agent calls: Base, and on the proxy the session token (Key) its credential is.
type Endpoint struct {
	Base   string
	Key    string
	Routed bool
}

// RunUnit is the run's overlay unit as its launch reads it: the endpoint --direct or the overlay chose, else none.
func RunUnit(ctx context.Context) (route.Route, error) {
	o, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil {
		return route.Route{}, fmt.Errorf("overlay: %w", err)
	}
	r := o.Route()
	if e, _ := ctx.Value(endpointKey{}).(string); e != "" {
		r.Endpoint = e
	}
	return r, nil
}

// EndpointURL is unit r's base on row p: a URL is checked against the row before any credential goes to it (no suffix).
func EndpointURL(ctx context.Context, p *providers.Provider, r route.Route, dialect string) (Endpoint, error) {
	name, isURL, err := endpointName(ctx, p, r)
	if err != nil {
		return Endpoint{}, err
	}
	if isURL || name == EndpointDirect {
		if host := egress.HostContext(ctx); host != "" && (isURL || r.Endpoint == EndpointDirect) {
			return Endpoint{}, fmt.Errorf("endpoint %s cannot be combined with --remote %s: it would bypass the egress host", EndpointDirect, host)
		}
		base, _ := p.Route(dialect)
		if isURL {
			base = name
		}
		return Endpoint{Base: base}, nil
	}
	rb, key, err := launchRouter(ctx, p.Name)
	if err != nil {
		return Endpoint{}, fmt.Errorf("router: %w", err)
	}
	return Endpoint{Base: proxy.SessionBase(rb, p.Name), Key: key, Routed: true}, nil
}

// endpointName is r's endpoint as proxy, direct, a team label or a checked URL; a keyless row is always direct.
func endpointName(ctx context.Context, p *providers.Provider, r route.Route) (name string, isURL bool, err error) {
	keyed := p.Auth.Method() != providers.AuthNone
	name = r.Endpoint
	if isURL = strings.Contains(name, "://"); !isURL {
		if name == "" && keyed {
			return EndpointProxy, false, nil
		}
		if name == "" || !keyed {
			return EndpointDirect, false, nil
		}
		return name, false, nil
	}
	if err = unitMatchesRow(p, r); err != nil {
		return "", false, err
	}
	name = strings.TrimRight(name, "/")
	if keyed && isRouterURL(ctx, name) {
		return EndpointProxy, false, nil
	}
	return name, true, urlMatchesRow(p, name)
}

// Endpoint short names; any other short name is a proxy team route (its scope read from the overlay).
const (
	EndpointProxy  = "proxy"
	EndpointDirect = "direct"
)

// Router seams (tests stub these so no daemon is spawned); EnsureRouter starts or finds the loopback router.
var (
	EnsureRouter            = ensureRouter
	MintSession             = proxy.MintScopedToken // mints a router session token for a profile set and pid
	MintSessionWithFailover = proxy.MintScopedTokenWithFailover
)

// ensureRouter is the proxy base (a route walk for a scoped agent); --remote adds /via/<host>, a dispatch /d/<id>.
func ensureRouter(ctx context.Context) (string, error) {
	base, err := ensureProxyRoute(ctx)
	if err != nil {
		return base, err
	}
	if host := egress.HostContext(ctx); host != "" {
		if _, err := egress.Ensure(ctx, host); err != nil {
			return "", err
		}
		base = proxy.ViaBaseContext(ctx, base)
	}
	id, _ := ctx.Value(dispatchIDKey{}).(string)
	if id == "" {
		return base, nil
	}
	return proxy.TaggedBase(ctx, base, id), nil
}

// refuseDirectContext rejects --direct under --remote: a direct agent calls the provider itself, around the tunnel.
func refuseDirectContext(ctx context.Context, direct bool) error {
	if direct && egress.HostContext(ctx) != "" {
		return fmt.Errorf("--direct cannot be combined with --remote %s: a direct agent would bypass the egress host", egress.HostContext(ctx))
	}
	return nil
}

type endpointKey struct{}

// WithEndpoint sets the run's overlay endpoint in ctx; WithDirect sets it to direct.
func WithEndpoint(ctx context.Context, endpoint string) context.Context {
	return context.WithValue(ctx, endpointKey{}, endpoint)
}

// WithDirect is the overlay's `endpoint: direct`: the agent gets the provider's own route and credential.
func WithDirect(ctx context.Context) context.Context {
	return WithEndpoint(ctx, EndpointDirect)
}

// IsDirect reports a run whose unit endpoint is direct, set by --direct or by its overlay (D2); a bad overlay is not.
func IsDirect(ctx context.Context) bool {
	u, err := RunUnit(ctx)
	return err == nil && u.Endpoint == EndpointDirect
}

type launchDryKey struct{}

// IsDryRun is true on a --print-env preview; an engine's Wire reads it to leave no per-run files behind.
func IsDryRun(ctx context.Context) bool { v, _ := ctx.Value(launchDryKey{}).(bool); return v }

// routedProvider is a copy of p whose requests the router attributes to this agent and identity.
func (s Schema) routedProvider(ctx context.Context, p *providers.Provider) *providers.Provider {
	rp := *p
	rp.Headers = map[string]string{proxy.AgentHeader: s.Name} // the router adds the provider's own headers upstream
	if id := providers.IdentityFrom(ctx); id != "" {
		rp.Headers[proxy.IdentityHeader] = id
	}
	return &rp
}

// PreviewRouterBase returns the loopback router base for --print-env without starting the daemon.
func PreviewRouterBase(ctx context.Context) string {
	base := proxy.Base(proxy.DefaultPort)
	if st, ok := proxy.Running(ctx); ok {
		base = proxy.Base(st.Port)
	}
	return proxy.ViaBaseContext(ctx, base)
}

// previewScopedBase is the router base a scoped dispatch would walk to, stamped so the preview env shows its proxy.
func previewScopedBase(ctx context.Context) string {
	if agent, _ := ctx.Value(scopedProxyKey{}).(string); agent != "" {
		preview := func(ctx context.Context) (string, error) { return PreviewRouterBase(ctx), nil }
		if c, base, _, err := chooseRoute(ctx, agent, routeCands(ctx), nil, preview); err == nil {
			if id, _ := ctx.Value(dispatchIDKey{}).(string); id != "" && !Peeking(ctx) { // a dry run never writes the record
				NoteProxy(id, c.label())
				routeMu.Lock()
				chosenByID[id] = c.label()
				routeMu.Unlock()
			}
			return base
		}
	}
	return PreviewRouterBase(ctx)
}

// launchRouter previews routing without starting a daemon or minting a credential.
func launchRouter(ctx context.Context, profile string) (string, string, error) {
	if dry, _ := ctx.Value(launchDryKey{}).(bool); dry {
		return previewScopedBase(ctx), "<redacted>", nil
	}
	base, err := EnsureRouter(ctx)
	if err != nil {
		return "", "", err
	}
	key, err := routerKey(ctx, base, profile)
	return base, key, err
}

type autoFailoverKey struct{}

// WithAutoFailover marks ctx for server-side same-provider failover (never widens child token paths).
func WithAutoFailover(ctx context.Context, provider string) context.Context {
	if provider == "" {
		return ctx
	}
	return context.WithValue(ctx, autoFailoverKey{}, provider)
}

// AutoFailoverProvider is the provider group allowed for server-side failover on auto-picked sessions, else "".
func AutoFailoverProvider(ctx context.Context) string {
	v, _ := ctx.Value(autoFailoverKey{}).(string)
	return v
}

// routerKey is the session token a routed child holds, scoped by TokenScope; never the router secret.
func routerKey(ctx context.Context, routerBase, profile string) (string, error) {
	if fp := AutoFailoverProvider(ctx); fp != "" {
		tok, err := SessionTokenWithFailover(ctx, routerBase, fp, profile)
		if err != nil {
			return "", fmt.Errorf("session token for profile %s: %w", profile, err)
		}
		return tok, nil
	}
	scope, err := TokenScope(ctx, profile)
	if err != nil {
		return "", err
	}
	tok, err := SessionToken(ctx, routerBase, scope...)
	if err != nil {
		return "", fmt.Errorf("session token for profiles %s: %w", strings.Join(scope, ","), err)
	}
	return tok, nil
}

// TokenScope is a proxied child's token scope: profile alone inside databricks:<p>, else + extra + the fallback ladder.
func TokenScope(ctx context.Context, profile string, extra ...string) ([]string, error) {
	fence := route.Fence{}
	if plan, ok := PlanOf(ctx); ok {
		fence = plan.admitLocal(plan.Fence, profile)
	} else if f, err := proxy.ConfinementFence(ctx); err != nil {
		return nil, fmt.Errorf("token scope: %w", err)
	} else {
		fence = f
	}
	if !fence.Open && len(fence.Profiles) == 0 { // fail closed, but say why: a plan whose fence admits nothing
		return nil, fmt.Errorf("token scope: the confinement fence admits no profile (%s refused)", profile)
	}
	if !fence.Allows(profile) {
		return nil, fmt.Errorf("token scope: %s is outside the confinement fence (%s)", profile, strings.Join(fence.Profiles, ","))
	}
	if !fence.Open { // confinement never widens, nor moves to a sibling workspace
		return []string{profile}, nil
	}
	reg, err := providers.Load()
	if err != nil {
		return nil, fmt.Errorf("token scope: %w", err)
	}
	out := slices.Concat([]string{profile}, extra, reg.Fallback) // Load already refused unknown fallback names
	return slices.Compact(slices.Sorted(slices.Values(out))), nil
}

// sessionToken is one router+profile-set token slot; its own lock keeps a slow mint from stalling other sets.
type sessionToken struct {
	mu     sync.Mutex
	tok    string
	minted time.Time
}

// sessionTokenMaxAge re-mints well inside the router's 7-day idle session life, so no process holds a dead token.
const sessionTokenMaxAge = time.Hour

// sessionTokens holds one session token per router base and profile set, bound to this pid (it dies with the process).
var (
	sessionMu     sync.Mutex
	sessionTokens = map[string]*sessionToken{}
)

// SessionToken mints the token for profiles (a TokenScope set) once per router, so batch hops never fill the cap.
func SessionToken(ctx context.Context, routerBase string, profiles ...string) (string, error) {
	return SessionTokenWithFailover(ctx, routerBase, "", profiles...)
}

// mintFence is the plan's fence when it has one (open or naming profiles), else the overlay's confinement.
func mintFence(ctx context.Context) (route.Fence, error) {
	if plan, ok := PlanOf(ctx); ok && (plan.Fenced || plan.Fence.Open || len(plan.Fence.Profiles) > 0) {
		return plan.Fence, nil
	}
	return proxy.ConfinementFence(ctx)
}

// SessionTokenWithFailover mints a token strictly bound to profiles, with optional server-side same-provider failover.
func SessionTokenWithFailover(ctx context.Context, routerBase, failoverProvider string, profiles ...string) (string, error) {
	f, err := mintFence(ctx)
	if err != nil {
		return "", err
	}
	f = localFenced(ctx, f, profiles)
	if i := slices.IndexFunc(profiles, func(p string) bool { return !f.Allows(p) }); i >= 0 {
		return "", fmt.Errorf("session token: %s is outside the plan fence (%s)", profiles[i], strings.Join(f.Profiles, ","))
	}
	fence, open := f.Profiles, f.Open
	routerBase, _, _ = strings.Cut(routerBase, proxy.DispatchPrefix) // one slot per router, not per dispatch
	ctx = proxy.WithFence(ctx, fence, open)                          // one snapshot for the slot key and the mint
	key := routerBase + "|" + strings.Join(profiles, ",") + "|open"
	if !open {
		key = routerBase + "|" + strings.Join(profiles, ",") + "|fence:" + fmt.Sprintf("%q", fence)
	}
	if failoverProvider != "" {
		key += "|failover:" + failoverProvider
	}
	sessionMu.Lock()
	e := sessionTokens[key]
	if e == nil {
		e = &sessionToken{}
		sessionTokens[key] = e
	}
	sessionMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.tok != "" && time.Since(e.minted) < sessionTokenMaxAge {
		return e.tok, nil
	}
	var tok string
	if localProxyBase(routerBase) {
		tok, err = signLocalToken(ctx, profiles, failoverProvider)
	} else if failoverProvider == "" {
		tok, err = MintSession(ctx, profiles, os.Getpid())
	} else {
		tok, err = MintSessionWithFailover(ctx, profiles, os.Getpid(), failoverProvider)
	}
	if err != nil {
		return "", err
	}
	e.tok, e.minted = tok, time.Now()
	return tok, nil
}

// sessionInvalid is why the proxies would refuse a token, nil when they would accept it; a seam for tests.
var sessionInvalid = proxy.SessionInvalid

// refusedSessionSlots is cached slots for profile ("" = all) the proxies refuse; unverified: one could not be judged.
func refusedSessionSlots(profile string) (out []*sessionToken, unverified bool) {
	sessionMu.Lock()
	slots := slices.Collect(maps.Values(sessionTokens))
	sessionMu.Unlock()
	for _, e := range slots {
		e.mu.Lock()
		tok := e.tok
		e.mu.Unlock()
		if c, ok := proxy.PeekSessionClaims(tok); tok == "" || (ok && profile != "" && !slices.Contains(c.Profiles, profile)) {
			continue
		}
		switch err := sessionInvalid(tok, ""); {
		case errors.Is(err, proxy.ErrSessionUnverified):
			unverified = true
		case err != nil:
			out = append(out, e)
		}
	}
	return out, unverified
}

// ProxySessionRefused reports a token for profile ("" = any) refused or unjudgeable: a 401 then is no provider fault.
func ProxySessionRefused(profile string) bool {
	out, unverified := refusedSessionSlots(profile)
	return len(out) > 0 || unverified
}

// proxyRefusal: err carries the proxy's typed refusal, or this process holds a token the proxies refuse.
func proxyRefusal(account string, err error) bool {
	return strings.Contains(err.Error(), proxy.RefusalSession) || ProxySessionRefused(accountProfile(account))
}

// markProxyRefusal records on a failed auth attempt, as it ends, whether the proxy refused its own session token.
func markProxyRefusal(ctx context.Context, e *retry.Error, err error) {
	if e == nil || !e.IsAuth() || e.ProxyRefused {
		return
	}
	account := ""
	if h := retry.Held(ctx); h != nil {
		account = h.Account
	}
	e.ProxyRefused = proxyRefusal(account, err)
}

// accountProfile is <p> of a "<provider>·<p>" account, "" (any profile) for any other account shape.
func accountProfile(account string) string {
	_, p, _ := strings.Cut(account, "·")
	return p
}

// dropRefusedSessions clears definitely refused slots so the next launch mints; true when it cleared any.
func dropRefusedSessions() bool {
	slots, _ := refusedSessionSlots("")
	for _, e := range slots {
		e.mu.Lock()
		e.tok = ""
		e.mu.Unlock()
	}
	return len(slots) > 0
}

// recoverSession wraps an auth Recover: once per run, a proxy-refused token is re-minted and the attempt retried.
func recoverSession(next func(context.Context) error) func(context.Context) error {
	used := false // retry.Do calls Recover from one goroutine, between attempts
	return func(ctx context.Context) error {
		if !used && dropRefusedSessions() {
			used = true
			return nil
		}
		if next == nil {
			return errors.New("no credential refresh for this provider")
		}
		return next(ctx)
	}
}

// ResetSessionTokens forgets every cached session token; a test that swaps MintSession calls it.
func ResetSessionTokens() {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	clear(sessionTokens)
}

// login runs the agent on its own subscription sign-in; a login provider serves only the CLI it names.
func login(ctx context.Context, e Driver, p *providers.Provider, model string, h *Headless) ([]string, []string, error) {
	if !e.LoginServes(p) {
		return nil, nil, fmt.Errorf("%s: provider %s is the %s sign-in; use claude-code %s --profile %s", e.Name(), p.Name, p.Auth.Login, p.Auth.Login, p.Name)
	}
	return e.Login(ctx, p, model, h)
}

// StubRouter points configure at base (unstubbed Ensure would relaunch the test binary as the daemon).
func StubRouter(base string) (restore func()) {
	oe := EnsureRouter
	EnsureRouter = func(context.Context) (string, error) { return base, nil }
	return func() { EnsureRouter = oe }
}

// StubProxyForTest stubs the router at base and session mints, which answer token, for a test binary (from TestMain).
func StubProxyForTest(base, token string) {
	EnsureRouter = func(context.Context) (string, error) { return base, nil }
	MintSession = func(context.Context, []string, int) (string, error) { return token, nil }
	MintSessionWithFailover = func(context.Context, []string, int, string) (string, error) { return token, nil }
	retry.SharedPoll = 25 * time.Millisecond
}

// NoticeOut is where launch and agent-fallback notices print; tests discard it (also via other packages' TestMain).
var NoticeOut io.Writer = os.Stderr

// ClaudeLaunch is a resolved Claude Code launch: the binary, its argv and env, and the route keys the plan set.
type ClaudeLaunch struct {
	Binary    string
	Argv, Env []string
	Set       map[string]string
}

// ClaudeOptions picks the session route for a Claude launch.
type ClaudeOptions struct {
	Provider, Model string
	KeepEnv         []string
	Dispatch        bool
	ProfileAsked    bool   // the dispatch named Provider; false when it is the session default
	WorkDir         string // the run's folder for the plan home; empty is the process cwd
	Codemode        string // the resolved code mode; the launch's settings carry the vendor var when on
}

// Launcher resolves a Claude launch; the claude package registers the default and tests fake it.
type Launcher interface {
	Claude(ctx context.Context, o ClaudeOptions, args []string) (ClaudeLaunch, error)
}

// defaultLauncher is the Launcher the one Register that supplies it installs; the Client hands it to new runs.
var defaultLauncher Launcher

// LaunchOptions are the harness flags consumed before passthrough.
type LaunchOptions struct {
	Values      proc.Values `json:"-"`
	Provider    string      // the profile name from --profile (field name kept until the agent lane moves off it)
	Model       string      // alias, canonical version or wire id, this launch only
	Alias       string      // opus|sonnet|haiku|fable: the main-loop model; the other slots keep their own pins
	PrintEnv    bool
	Direct      bool     // agents only: skip the proxy, hand the CLI the profile route
	KeepEnv     []string // names the credential scrub must not drop, from --keep-env
	File        string   // codex only: a config.toml whose keys ride as -c overrides after the harness's, from -f
	Overlay     string   // --overlay <value>; empty reads $COWORKER_OVERLAY
	Dispatch    bool
	Asked       bool   // Provider was named by the dispatch, not filled from the session profile
	Binary      string // launcher only: the native claude to exec (VS Code wrapper's bundled path)
	Route       route.Route
	ProfileFlag bool   // --profile was typed on this command line
	ModelFlag   bool   // --model was typed on this command line
	Resumed     bool   // launched with -r/--resume from a saved session overlay
	WorkDir     string // claude dispatch: the run's folder for the plan home
	Codemode    string // claude dispatch: the resolved code mode
}

func (o *LaunchOptions) launchFlagSetter(name string, claude bool) func(string) {
	fields := map[string]*string{"--profile": &o.Provider, "--model": &o.Model, "--overlay": &o.Overlay}
	if !claude {
		fields["-f"], fields["--file"] = &o.File, &o.File
	}
	if field := fields[name]; field != nil {
		switch name {
		case "--profile":
			return func(v string) { o.Provider, o.Route, o.ProfileFlag = v, route.FromWord(v), true }
		case "--model":
			return func(v string) { o.Model, o.ModelFlag = v, true }
		}
		return func(v string) { *field = v }
	}
	if name == "--keep-env" {
		return func(v string) { o.KeepEnv = append(o.KeepEnv, strings.Split(v, ",")...) }
	}
	return nil
}

// LaunchFile is a 0600 per-launch config Exec writes before the child starts; a pid-named one is swept on exit.
type LaunchFile struct {
	Path string
	Data []byte
}

// Plan is a fully resolved launch: exec Binary with Argv under the base env minus Unset plus Set.
type Plan struct {
	Values      proc.Values `json:"-"`
	Binary      string
	Agent       string // the launched agent, for RecordOverlayDebug at the exec site
	Argv        []string
	Set         map[string]string
	Unset       []string
	Keep        []string     // names the credential scrub must not drop, from LaunchOptions.KeepEnv
	CLI         bool         // true for an agent CLI child: HARNESS_VAULT_KEY is scrubbed too (never for Claude itself)
	Files       []LaunchFile // written 0600 by WriteFiles before the child starts
	Warnings    []string
	ForeignBase bool   // the shell's ANTHROPIC_BASE_URL differs from the profile's: no harness credential may go there
	Profile     string // the profile an agent CLI launch resolved
	Lane        string // quick lane Before creates and enters (interactive claude from a main checkout)
	Before      func() `json:"-"` // runs just before the exec
	// Start gates the launch: a non-nil stop runs the child attached, then stop(); nil keeps exec. Not set by --print-env.
	Start func(ctx context.Context, env, argv []string) (outEnv, outArgv []string, stop func(), err error) `json:"-"`
	Unit  route.Route                                                                                      // the launch's own unit; the child's overlay carries it whole, so /clear and a fork keep it
}

// Env applies the plan to base (KEY=VALUE list).
func (p Plan) Env(base []string) []string {
	return p.envWith(base, customEnv())
}

// customEnv is the vault env bucket (@secret refs via vault.Lookup); an unresolved ref is warned and left out.
var customEnv = func() map[string]string {
	errored := map[string]bool{}
	vals, missing, err := providers.ResolveCustomEnv(func(k string) (string, bool) {
		v, _, err := vault.Lookup(k)
		if err != nil {
			fmt.Fprintf(NoticeOut, "claude-code: custom env %s: %v; not set\n", k, err)
			errored[k] = true
			return "", false
		}
		return v, v != ""
	})
	if err != nil {
		fmt.Fprintf(NoticeOut, "claude-code: custom env unreadable: %v\n", err)
	}
	for _, k := range missing {
		if errored[k] {
			continue // already warned above with the real error
		}
		fmt.Fprintf(NoticeOut, "claude-code: custom env %s: its @secret is missing from the vault or not allowed (route or harness secret); not set\n", k)
	}
	return vals
}

// envWith layers base, then custom (user vars), then Set; Unset and Set beat custom; CODEMODE stays out.
func (p Plan) envWith(base []string, custom map[string]string) []string {
	p.Set = vaultLayer(p.Set, p.Unset, custom)
	return p.plainEnv(base)
}

// envMode is the deny scrub this plan's child gets: agent CLIs also lose HARNESS_VAULT_KEY.
func (p Plan) envMode() EnvMode {
	if p.CLI {
		return EnvAgent
	}
	return EnvClaude
}

// plainEnv is the plan as an EnvSpec: base scrubbed, minus Unset and Set names, then Set in name order.
func (p Plan) plainEnv(base []string) []string {
	set := proc.Values(p.Set).Env()
	spec := EnvSpec{Mode: p.envMode(), Base: append([]string{}, base...), Keep: p.Keep, Unset: p.Unset, Set: set, Agent: p.Agent}
	ctx := context.Background()
	if p.Values != nil {
		ctx = proc.WithValues(ctx, p.Values)
		spec.Base = runEnviron(ctx)
	}
	return spec.Environ(ctx) // interactive: no batch isolation
}

// envRedactors blank the secrets inside a structured env value (key -> redactor), filled by Register.
var envRedactors = map[string]func(string) string{}

// Print writes the resolved launch; header values are masked since static headers may carry secrets.
func (p Plan) Print(w io.Writer) {
	fmt.Fprintf(w, "binary   %s\nargv     %s\n", p.Binary, redactQuoted(strings.Join(p.Argv, " ")))
	for _, k := range p.unsetNames() {
		fmt.Fprintf(w, "unset    %s\n", k)
	}
	for _, k := range slices.Sorted(maps.Keys(p.Set)) {
		v := p.Set[k]
		switch {
		case providers.IsSecretName(k):
			v = "<redacted>"
		case envRedactors[k] != nil:
			v = redactQuoted(envRedactors[k](v))
		}
		fmt.Fprintf(w, "set      %s=%s\n", k, v)
	}
	planSet := p.foldedSet()
	for _, k := range slices.Sorted(maps.Keys(providers.CustomEnv())) {
		switch {
		case planSet[proc.EnvFold(k)] || slices.ContainsFunc(p.Unset, func(u string) bool { return proc.EnvNameEqual(u, k) }):
			fmt.Fprintf(w, "custom   %s (overridden by the launch)\n", k)
		default:
			fmt.Fprintf(w, "custom   %s (vault env)\n", k)
		}
	}
	for _, f := range p.Files {
		fmt.Fprintf(w, "overlay  %s\n%s\n", f.Path, redactQuoted(string(f.Data)))
	}
	for _, warn := range p.Warnings {
		fmt.Fprintf(w, "warning  %s\n", warn)
	}
}

// foldedSet is the plan's Set names under the env case rule.
func (p Plan) foldedSet() map[string]bool {
	out := make(map[string]bool, len(p.Set))
	for k := range p.Set {
		out[proc.EnvFold(k)] = true
	}
	return out
}

// unsetNames is every inherited var this plan drops: the Anthropic wipe list plus the credential scrub, minus its sets.
func (p Plan) unsetNames() []string {
	ctx := withLaunchAgent(valuesContext(context.Background(), p.Values), p.Agent)
	names := map[string]bool{}
	set := p.foldedSet()
	environ := runEnviron(ctx)
	for _, k := range p.Unset {
		if !set[proc.EnvFold(k)] && slices.ContainsFunc(environ, func(kv string) bool {
			name, v, _ := strings.Cut(kv, "=")
			return v != "" && proc.EnvNameEqual(name, k)
		}) {
			names[k] = true
		}
	}
	_, dropped := p.envMode().scrub(ctx, environ, p.Keep)
	for _, k := range dropped {
		if !set[proc.EnvFold(k)] {
			names[k] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// WriteFiles writes the per-launch files the argv and env name.
func (p Plan) WriteFiles() error {
	for _, f := range p.Files {
		if _, err := paths.WriteIfChanged(f.Path, f.Data, 0o600); err != nil { // overlay paths are content-addressed
			return err
		}
	}
	return nil
}

// recordEnv is the env Exec hands the child, recorded to COWORKER_OVERLAY_DEBUG; --print-env calls it as a dry exec.
func (p Plan) recordEnv() []string {
	env := p.Env(os.Environ())
	agentconfig.RecordOverlayDebug(p.Agent, env)
	return env
}

// Exec writes the launch files and replaces this process with the target.
func (p Plan) Exec() error {
	if err := p.WriteFiles(); err != nil {
		return err
	}
	for _, w := range p.Warnings {
		fmt.Fprintln(os.Stderr, "claude-code: warning:", w)
	}
	if p.Before != nil {
		p.Before()
	}
	// exec ends this process: a refresh token already sent must reach the vault first
	providers.FinishExchanges()
	env, argv := p.recordEnv(), p.Argv
	if p.Start != nil {
		outEnv, outArgv, stop, err := p.Start(context.Background(), env, argv)
		if err != nil {
			return err
		}
		if stop != nil {
			code, err := proc.RunForwarding(p.Binary, outArgv, outEnv, os.Stdin, os.Stdout, os.Stderr)
			stop()
			if err != nil {
				return err
			}
			if code < 0 { // a signal killed the child
				code = 1
			}
			os.Exit(code)
		}
	}
	return proc.Exec(p.Binary, argv, env)
}

// quotedRE is one double-quoted string; codex -c TOML and opencode JSON carry static provider headers in them.
var quotedRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`"(?:[^"\\]|\\.)*"`) })

// redactQuoted masks every credential-shaped quoted string in s.
func redactQuoted(s string) string {
	return quotedRE().ReplaceAllStringFunc(s, func(q string) string {
		inner := q[1 : len(q)-1]
		if textutil.LooksSecret(inner) || textutil.RedactSecrets(inner) != inner {
			return `"<redacted>"`
		}
		return q
	})
}

var _ = schemas.Register(schemas.Format{
	Name: "settings-overlay", Owner: "internal/agent", Kind: schemas.Derived,
	Glob:    func() string { return filepath.Join(paths.StateDir(), "overlay-*.json") },
	Version: 1, Keep: "rewritten on every launch; Claude Code reads it, so no schema field",
})

// CheckRouteNames refuses an overlay set or unset name that route (KEY=VALUE, before the overlay is appended) sets.
func CheckRouteNames(route, set, unset []string) error {
	own := map[string]bool{}
	for _, kv := range route {
		k, _, _ := strings.Cut(kv, "=")
		own[proc.EnvFold(k)] = true
	}
	for _, op := range []struct {
		verb  string
		names []string
	}{{"set", set}, {"unset", unset}} {
		for _, n := range op.names {
			if own[proc.EnvFold(n)] {
				return notStartedError{fmt.Errorf("overlay %s %s: set by the launch for its route; use --profile", op.verb, n)}
			}
		}
	}
	return nil
}

// notStartedError is a launcher refusal raised before any child process starts; the attempt marks it NotStarted.
type notStartedError struct{ error }

func (e notStartedError) Unwrap() error { return e.error }

// checkOverlay refuses an overlay that sets or unsets a name the plan's launch sets for its route.
func (p Plan) checkOverlay(r agentconfig.Resolved) error {
	planSet := p.foldedSet()
	for _, k := range slices.Sorted(maps.Keys(r.Set)) {
		if planSet[proc.EnvFold(k)] {
			return fmt.Errorf("overlay set %s: set by the launch for its route; use --profile", k)
		}
	}
	for _, k := range r.Unset {
		if planSet[proc.EnvFold(k)] {
			return fmt.Errorf("overlay unset %s: set by the launch for its route; use --profile", k)
		}
	}
	return nil
}

// ApplyOverlay layers r under req's --env (the shorthand wins); the child's $COWORKER_OVERLAY is the confinement only.
func (req RunOptions) ApplyOverlay(ctx context.Context, r agentconfig.Resolved) RunOptions {
	_, values := RunValues(ctx, req.Values)
	if len(r.Set)+len(r.Unset)+len(r.Keep) == 0 && values[route.OverlayVar] == "" {
		req.Unset = append(slices.Clone(req.Unset), route.OverlayVar) // never the process env's copy
		return req
	}
	req.Env = append(proc.Values(r.Set).Env(), req.Env...)
	req.KeepEnv = slices.Concat(req.KeepEnv, r.Keep)
	req.Unset = slices.Concat(req.Unset, r.Unset, []string{route.OverlayVar}) // Environ re-adds the confinement
	req.OverlaySet, req.OverlayUnset = slices.Sorted(maps.Keys(r.Set)), r.Unset
	return req
}

// withOverlay layers r over an interactive plan like ApplyOverlay; the vault's standing document never reaches it.
func (p Plan) withOverlay(r agentconfig.Resolved) Plan {
	set := maps.Clone(r.Set)
	if set == nil {
		set = map[string]string{}
	}
	planSet := p.foldedSet()
	maps.DeleteFunc(set, func(k string, _ string) bool { return planSet[proc.EnvFold(k)] })
	maps.Copy(set, p.Set)
	if doc := childDoc(p.childOverlay()); doc != "" {
		set[route.OverlayVar] = doc
	}
	p.Set, p.Keep = set, slices.Concat(p.Keep, r.Keep)
	unset := slices.DeleteFunc(slices.Clone(r.Unset), func(k string) bool { return planSet[proc.EnvFold(k)] })
	p.Unset = slices.Concat(p.Unset, unset, []string{route.OverlayVar})
	return p
}

// confinementOverlay is the overlay a child of ctx's run gets, on the run's resolved unit.
func confinementOverlay(ctx context.Context) agentconfig.Overlay {
	provider, profile, _ := router.OverlayRoute(ctx)
	return ChildOverlay(ctx, provider, profile)
}
