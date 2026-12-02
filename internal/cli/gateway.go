package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/doctor"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/proxy/server"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// cmdGateway dispatches the gateway verb tree.
func cmdGateway(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "help":
			gatewayPage.Fprint(os.Stdout)
			return 0
		case "proxy":
			return cmdGatewayProxy(args[1:])
		case "resolve":
			return cmdGatewayResolve(args[1:])
		case "jev":
			return cmdGatewayJev(args[1:])
		}
		if !strings.HasPrefix(args[0], "-") {
			return helptext.Fail("gateway: unknown command %q (proxy, resolve, jev)", args[0])
		}
	}
	return gatewayRoute(args)
}

// printProxyState renders the proxy status block and writes it once; a write error is returned.
func printProxyState(ps proxy.Status) error {
	var buf bytes.Buffer
	if ps.Running {
		fmt.Fprintf(&buf, "proxy     running  pid %d  %s  since %s\n", ps.PID, ps.URL, ps.Started)
	} else {
		fmt.Fprintf(&buf, "proxy     not running  (log %s)\n", ps.Log)
	}
	if len(ps.Fallback) == 0 {
		buf.WriteString("fallback  none\n")
	} else {
		fmt.Fprintln(&buf, "fallback ", strings.Join(ps.Fallback, " → "))
	}
	if ps.Cache != "" {
		fmt.Fprintln(&buf, "cache    ", ps.Cache, " (hits/misses/refreshes/evictions)")
	}
	return stdoutf("", "%s", buf.String())
}

// proxyOpts are `gateway proxy`'s flag values.
type proxyOpts struct {
	start, stop, restart, status, serve bool
	ifChanged, force, dry               bool
	port                                int
	scope                               string
	format                              *string
	clientToken, revokeClientToken      string
	secret                              *bool
}

func proxyFlags() (*flag.FlagSet, *proxyOpts) {
	fs := helptext.NewFlagSet("gateway proxy", helptext.Page{
		Usage: "claude-code gateway proxy [--start|--stop|--restart|--status|--serve]", // FLAGS lists the rest
		About: "The loopback proxy that translates Anthropic requests for OpenAI-style\n" +
			"providers and falls back across the registry's fallback chain. No flag = --status.\n" +
			"--restart with --if-changed, --force or --dry-run only reports/restarts a running proxy and its tunnels.\n" +
			"Plain --restart starts the proxy even if none ran and leaves the tunnels running.",
	})
	o := &proxyOpts{}
	fs.BoolVar(&o.start, "start", false, "start the background proxy if needed; print its base URL")
	fs.BoolVar(&o.stop, "stop", false, "stop the background proxy; stays down until the next start")
	fs.BoolVar(&o.restart, "restart", false, "stop the proxy if running, then start it; print its base URL")
	fs.BoolVar(&o.ifChanged, "if-changed", false, "with --restart: only if the proxy is not on the installed binary")
	fs.BoolVar(&o.force, "force", false, "with --restart: restart despite requests in flight")
	fs.BoolVar(&o.dry, "dry-run", false, "with --restart: report what would restart; change nothing")
	fs.BoolVar(&o.status, "status", false, "proxy pid, URL and the profile fallback chain; exit 1 when not running")
	fs.BoolVar(&o.serve, "serve", false, "run the proxy in the foreground until interrupted")
	fs.IntVar(
		&o.port,
		"port",
		proxy.DefaultPort,
		"with --serve: loopback port (a busy port held by an older proxy is reclaimed; a foreign holder "+
			"of the default port moves to a free one, recorded in proxy.json; other busy ports are an error)",
	)
	fs.StringVar(&o.scope, "scope", "", "with --serve: serve one scoped proxy for <team>@<id> on a free port (no --port)")
	o.format = helptext.FormatFlagWithUsage(fs, "output: text|json (json: --status only)")
	fs.StringVar(&o.clientToken, "client-token", "", "with --secret: mint a named editor token; print it once")
	fs.StringVar(&o.revokeClientToken, "revoke-client-token", "", "delete the named editor token")
	o.secret = helptext.SecretFlag(fs)
	return fs, o
}

// check rejects stray args and flag combinations; ok is false when code is the exit status.
func (o *proxyOpts) check(fs *flag.FlagSet) (code int, ok bool) {
	if fs.NArg() > 0 {
		return helptext.Fail("gateway proxy: unexpected argument %q", fs.Arg(0)), false
	}
	if o.scope != "" && (!o.serve || flagSet(fs, "port")) {
		return helptext.Fail("gateway proxy: --scope needs --serve and takes no --port"), false
	}
	return o.checkCombos(fs)
}

// report reports a --restart that carries --if-changed, --force or --dry-run: it never starts a stopped proxy.
func (o *proxyOpts) report() bool { return o.restart && (o.ifChanged || o.force || o.dry) }

func (o *proxyOpts) modeCount() int {
	n := 0
	for _, b := range []bool{o.start, o.stop, o.restart, o.status, o.serve, o.clientToken != "", o.revokeClientToken != ""} {
		if b {
			n++
		}
	}
	return n
}

// flagSet reports whether name was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

func (o *proxyOpts) checkCombos(fs *flag.FlagSet) (code int, ok bool) {
	if o.modeCount() > 1 {
		return helptext.Fail("gateway proxy: at most one of --start, --stop, --restart, --status, --serve, " +
			"--client-token, --revoke-client-token"), false
	}
	if code, ok := o.checkTokenCombo(); !ok {
		return code, false
	}
	if code, ok := o.checkModeCombo(fs); !ok {
		return code, false
	}
	return 0, true
}

func (o *proxyOpts) checkTokenCombo() (int, bool) {
	if o.clientToken != "" && !*o.secret {
		return helptext.FailUsage("gateway proxy: --client-token needs --secret; the token prints once"), false
	}
	if *o.secret && o.clientToken == "" {
		return helptext.FailUsage("gateway proxy: --secret applies to --client-token only"), false
	}
	return 0, true
}

func (o *proxyOpts) checkModeCombo(fs *flag.FlagSet) (int, bool) {
	if flagSet(fs, "port") && !o.serve {
		return helptext.Fail("gateway proxy: --port needs --serve"), false
	}
	if !o.restart && (o.ifChanged || o.force || o.dry) {
		return helptext.Fail("gateway proxy: --if-changed, --force and --dry-run need --restart"), false
	}
	return o.checkFormatCombo()
}

func (o *proxyOpts) checkFormatCombo() (int, bool) {
	if *o.format == helptext.JSON && o.modeCount() > 0 && !o.status && !o.report() {
		return helptext.Fail("gateway proxy: --format json applies to --status only (or a --restart report)"), false
	}
	return 0, true
}

// cmdGatewayProxy is `gateway proxy`: at most one lifecycle flag, no flag = --status; stray args are errors.
func cmdGatewayProxy(args []string) int {
	fs, o := proxyFlags()
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if code, ok := o.check(fs); !ok {
		return code
	}
	ctx := context.Background()
	switch {
	case o.serve:
		return o.serveCmd(ctx)
	case o.start:
		return proxyStart(ctx)
	case o.report():
		return proxyRestartReport(o, *o.format)
	case o.restart:
		return proxyRestart(ctx)
	case o.stop:
		return proxyStopHold(ctx)
	case o.clientToken != "":
		return proxyClientToken(o.clientToken)
	case o.revokeClientToken != "":
		return proxyRevokeClientToken(o.revokeClientToken)
	}
	return proxyStatus(ctx, *o.format)
}

func proxyStart(ctx context.Context) int {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	base, err := proxy.Ensure(ctx)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	if _, err := fmt.Println(base); err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	return 0
}

// proxyClientToken mints name's client token and prints it once (check required --secret); the hint goes to stderr.
func proxyClientToken(name string) int {
	tok, err := server.MintClientToken(name)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	fmt.Fprintln(os.Stderr, "claude-code: this client token is shown once; store it in the client that needs it")
	return helptext.PrintSecrets("gateway proxy", true, helptext.Secret{Value: tok})
}

// proxyRevokeClientToken deletes name's client token; an unknown name exits 1.
func proxyRevokeClientToken(name string) int {
	existed, err := server.RevokeClientToken(name)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	if !existed {
		fmt.Fprintf(os.Stderr, "claude-code: no client token named %s\n", name)
		return 1
	}
	fmt.Printf("claude-code: revoked client token %s\n", name)
	return 0
}

func init() {
	proxy.RegisterFailureReporter(func(e proxy.FailureEvent) bool {
		ok, _ := worktree.ReportFailure(worktree.FailuresDir(), worktree.Failure{Kind: worktree.FailureKind(e.Kind), Subject: e.Subject, Summary: e.Summary, Log: e.Log, Time: e.Time})
		return ok
	})
}

// proxyServe runs the proxy in the foreground until SIGINT/SIGTERM.
func proxyServe(ctx context.Context, port int) int {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		if s, ok := <-sig; ok {
			cancel(fmt.Errorf("signal %v", s))
		}
	}()
	err := server.Serve(ctx, port)
	// proxy.log has no other exit line; a SIGKILL still cannot log (doctor reads the stale proxy.json)
	fmt.Fprintf(os.Stderr, "proxy: exiting (pid %d): %v\n", os.Getpid(), cmp.Or(context.Cause(ctx), err, errors.New("serve returned")))
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	return 0
}

func (o *proxyOpts) serveCmd(ctx context.Context) int {
	if o.scope != "" {
		return proxyServeScope(ctx, o.scope)
	}
	return proxyServe(ctx, o.port)
}

// proxyServeScope runs one scoped proxy for "<team>@<id>" until SIGINT/SIGTERM, then removes its scope file.
func proxyServeScope(ctx context.Context, spec string) int {
	team, id, ok := strings.Cut(spec, "@")
	if !ok || !proxy.ValidScopePart(team) || !proxy.ValidScopePart(id) {
		return helptext.Fail("gateway proxy: --scope wants <team>@<id> (lower-case letters, digits, . _ -), got %q", spec)
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := server.Open(ctx, proxy.Scope{Team: team, ID: id, Host: proxy.HostDetached})
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	defer s.Close()
	select {
	case <-ctx.Done():
	case <-s.Done():
		if ctx.Err() == nil {
			return helptext.Fail("gateway proxy: scoped server stopped unexpectedly")
		}
	}
	return 0
}

func proxyStatus(ctx context.Context, format string) int {
	ps, err := proxy.LoadStatus(ctx)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	if format == helptext.JSON {
		if code := helptext.WriteJSONOrFail("gateway proxy", ps); code != 0 {
			return code
		}
	} else if err := printProxyState(ps); err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	problems, err := printProxyTeams(format)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	if !ps.Running || problems > 0 {
		return 1
	}
	return 0
}

// printProxyTeams prints the team rows and `problem` lines (problems alone, to stderr, in JSON mode).
func printProxyTeams(format string) (problems int, err error) {
	lines, ps := doctor.ProxyTeams()
	if format == helptext.JSON {
		lines = nil
	}
	for _, p := range ps {
		lines = append(lines, "problem  "+p.String())
	}
	if len(lines) == 0 {
		return 0, nil
	}
	text := strings.Join(lines, "\n") + "\n"
	if format == helptext.JSON {
		_, err = fmt.Fprint(os.Stderr, text)
		return len(ps), err
	}
	return len(ps), stdoutf("", "%s", text)
}

// gatewayPage is bare `gateway`: the route pick and why, then the proxy status; never dispatches.
var gatewayPage = helptext.Page{
	Usage: "claude-code gateway [--model M] [--agent a] [--task T] [flags]\n" +
		"claude-code gateway proxy [--start|--stop|--restart|--status|--serve]\n" +
		"claude-code gateway jev [--status|--train|--attach|--stop|--options]",
	About: "Show which agent and model a task routes to: gated on availability, the pinned\n" +
		"profile and quota, then ordered by ladder rung, then account state, then weighted score; " +
		"then the loopback proxy's status.",
	Commands: [][2]string{{"proxy", "start, stop, restart or serve the loopback proxy"},
		{"resolve", "print the overlay and wire id a model string runs as"},
		{"jev", "train and inspect the Open-Jev classifier"}},
}

// previewFallback is the stored mode, or what a bare ask runs when none is set and the preview names no route.
func previewFallback(ctx context.Context, provider string, confinement route.Route) string {
	mode, origin := router.EffectiveFallback(ctx, "", providers.CustomEnv())
	if origin == "default" && provider == "" && confinement.IsZero() {
		return router.BareFallback(ctx)
	}
	return mode
}

// gatewayRoute runs the router pick, then the proxy status (text footer or the JSON "proxy" key).
func gatewayRoute(args []string) int {
	const name = "gateway"
	fs, q, overlay, format := gatewayFlags()
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() > 0 {
		return helptext.Fail(name+": unexpected argument %q", fs.Arg(0))
	}
	ctx := context.Background()
	confinement, err := applyGatewayFlags(ctx, fs, q, *overlay)
	if err != nil {
		return helptext.FailUsage(name+": %v", err)
	}
	if q.Fallback == "" {
		q.Fallback = previewFallback(ctx, q.Provider, confinement)
		if !router.ValidFallback(q.Fallback) {
			return helptext.Fail(name+": %s=%q unknown (%s)", router.EnvFallback, q.Fallback, strings.Join(route.FallbackModes, "|"))
		}
	}
	ctx, code := checkOverlayFlags(ctx, name, confinement, q.Profile, *format, q.Fallback, q.Agent, q.Model)
	if code != 0 {
		return code
	}
	return resolveGatewayRoute(ctx, *q, *format)
}

func applyGatewayFlags(ctx context.Context, fs *flag.FlagSet, q *agent.RouteReq, overlay string) (route.Route, error) {
	ov, prov, err := gatewayOverlay(ctx, fs, q, overlay)
	if err != nil {
		return route.Route{}, err
	}
	if prov.Typed("unit") {
		if k := previewDrops(ov.Route()); k != "" {
			return route.Route{}, fmt.Errorf("overlay %s does not change the preview; the route unit it takes is provider and profile", k)
		}
	}
	if err := refuseModelPrefix(q.Model); err != nil {
		return route.Route{}, err
	}
	if prov.Of("unit") == agentconfig.OriginFlag {
		return ask.TypedWorkspace(q.Profile), nil // a typed flag unit starts the pick; it fences nothing
	}
	return cmp.Or(ov.Confinement(), ask.TypedWorkspace(q.Profile)), nil
}

// gatewayFlags makes bare gateway's flag set: the route request, --overlay and --format.
func gatewayFlags() (fs *flag.FlagSet, q *agent.RouteReq, overlay, format *string) {
	fs = helptext.NewFlagSet("gateway", gatewayPage)
	q = &agent.RouteReq{Preview: true, Refresh: ask.RouteRefresh}
	overlay = new(string)
	ask.RegisterSharedRouteFlags(fs, ask.RouteFlagNames, &q.Model, &q.Profile, &q.Provider, &q.Fallback, overlay)
	fs.StringVar(&q.Agent, "agent", "", "the agent asked for; it leads when it passes the gates")
	fs.StringVar(&q.Task, "task", "", "task text the classifier reads when --model is absent")
	return fs, q, overlay, helptext.FormatFlag(fs)
}

func resolveGatewayRoute(ctx context.Context, q agent.RouteReq, format string) int {
	const name = "gateway"
	if err := ask.CheckArm(ctx, q.Agent, q.Profile, q.Provider, q.Model, false); err != nil {
		return helptext.FailUsage(name+": %v", err)
	}
	q.Profile, q.Provider = router.ConfineLeadContext(ctx, q.Agent, q.Profile, q.Provider)
	_, res, err := agent.PreviewRoute(ctx, q)
	if _, ok := errors.AsType[*agent.LeadError](err); ok {
		fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
		return 2
	}
	if err != nil {
		return helptext.Fail(name+": %v", err)
	}
	return renderGatewayRoute(ctx, name, res, format)
}

// gatewayOverlay applies the typed flags, --overlay and the inherited overlay through ApplyOverlay and sets q from it.
func gatewayOverlay(ctx context.Context, fs *flag.FlagSet, q *agent.RouteReq, value string) (agentconfig.Overlay, agentconfig.Provenance, error) {
	busy := ""
	if proc.IsTerminal(os.Stdin) {
		busy = "stdin is a terminal; pipe the JSON document in, or pass a file"
	}
	_, typed, inherited, err := ask.LoadOverlays(ctx, value, busy)
	if err != nil {
		return agentconfig.Overlay{}, nil, err
	}
	reg, err := providers.LoadShared()
	if err != nil {
		return agentconfig.Overlay{}, nil, fmt.Errorf("provider registry: %w", err)
	}
	flags, keys, err := gatewayFlagOverlay(reg, fs, q)
	if err != nil {
		return agentconfig.Overlay{}, nil, err
	}
	ov, prov, err := agentconfig.ApplyOverlay(reg, keys, flags, typed, inherited)
	if err != nil {
		return ov, prov, err
	}
	q.Model, q.Agent, q.Fallback = ov.Model, ov.Agent, ov.Fallback
	if !prov.Typed("unit") {
		return ov, prov, nil
	}
	q.Provider, q.Profile = ov.Provider, ov.Profile
	if ov.Profile == route.AutoArm && !helptext.Explicit(fs, "profile") { // a bare --provider leads on that provider
		q.Profile = ""
	}
	return ov, prov, nil
}

// gatewayFlagOverlay is the typed route flags as overlay keys; a lone --profile takes its registry row's provider.
func gatewayFlagOverlay(reg *providers.Registry, fs *flag.FlagSet, q *agent.RouteReq) (ov agentconfig.Overlay, keys []string, err error) {
	for _, k := range []struct {
		key string
		dst *string
		val string
	}{{"model", &ov.Model, q.Model}, {"agent", &ov.Agent, q.Agent}, {"fallback", &ov.Fallback, q.Fallback}} {
		if helptext.Explicit(fs, k.key) {
			*k.dst, keys = k.val, append(keys, k.key)
		}
	}
	if helptext.Explicit(fs, "tools") {
		ov.Tools = new(fs.Lookup("tools").Value.(flag.Getter).Get().(bool))
		keys = append(keys, "tools")
	}
	if !helptext.Explicit(fs, "profile") && !helptext.Explicit(fs, "provider") || q.Profile == agent.LeadSession {
		return ov, keys, nil
	}
	provider, err := resolveFlagProvider(reg, q.Profile, q.Provider)
	if err != nil {
		return ov, keys, err
	}
	ov.Provider, ov.Profile = provider, cmp.Or(q.Profile, route.AutoArm)
	return ov, append(keys, "unit"), nil
}

func resolveFlagProvider(reg *providers.Registry, profile, provider string) (string, error) {
	if profile == "" || provider != "" {
		return provider, nil
	}
	if row := reg.Row(profile); row != nil {
		return row.Provider, nil
	}
	if profile != route.AutoArm {
		return "", fmt.Errorf("unknown profile %q (see vault ls providers)", profile)
	}
	return "", nil
}

// previewDrops names the first route key the pick cannot honor (it only takes provider and profile), else "".
func previewDrops(r route.Route) string {
	for _, k := range []struct{ name, v string }{{"endpoint", r.Endpoint}, {"identity", r.Identity}, {"account", r.Account}} {
		if k.v != "" {
			return k.name
		}
	}
	return ""
}

// checkOverlayFlags applies the overlay's confinement to ctx and validates the flags; nonzero is the exit.
func checkOverlayFlags(ctx context.Context, name string, confinement route.Route, profile, format, fallback, want, model string) (context.Context, int) {
	ctx, err := ask.ApplyRouteOverlay(ctx, confinement, profile, want, model, fallback)
	if err != nil {
		helptext.Fail(name+": %v", err)
		return ctx, ask.ApplyCode(err)
	}
	if err := helptext.CheckFormat(format); err != nil {
		return ctx, helptext.BadFormat(name, err)
	}
	if !router.ValidFallback(fallback) {
		return ctx, helptext.Fail(name+": --fallback %q unknown (%s)", fallback, strings.Join(route.FallbackModes, "|"))
	}
	if want != "" && !slices.Contains(router.TableAgents, want) {
		return ctx, helptext.Fail(name+": --agent %q unknown (%s)", want, strings.Join(router.TableAgents, "|"))
	}
	return ctx, 0
}

func renderGatewayRoute(ctx context.Context, name string, res router.PickResult, format string) int {
	src := routeSources{Weights: providers.RouteWeightsSource()}
	pins, err := routePins(ctx)
	if err != nil {
		return helptext.Fail(name+": %v", err)
	}
	rj := newRouteJSON(res, src, pins)
	ps, err := proxy.LoadStatus(ctx)
	if err != nil {
		return helptext.Fail(name+": %v", err)
	}
	if format == helptext.JSON {
		return helptext.WriteJSONOrFail(name, routePayload{rj, ps})
	}
	var buf bytes.Buffer
	writeRoute(&buf, res, src, pins)
	if _, err := os.Stdout.Write(buf.Bytes()); err != nil {
		return helptext.Fail(name+": %v", err)
	}
	if err := printProxyState(ps); err != nil {
		return helptext.Fail(name+": %v", err)
	}
	return 0
}

// routePayload is `gateway --format json`: the route fields at the top level plus the proxy status.
type routePayload struct {
	routeJSON
	Proxy proxy.Status `json:"proxy"`
}

// routeSources names where each routing knob printed by `gateway` came from.
type routeSources struct {
	Weights string `json:"weights"` // "default" or "vault"
}

// routeJSON is the route pick plus where its knobs came from.
type routeJSON struct {
	Model      string             `json:"model"`
	Want       string             `json:"want,omitempty"`
	Weights    map[string]float64 `json:"weights"`
	Candidates []router.Candidate `json:"candidates"`
	Skipped    []router.Skip      `json:"skipped,omitempty"`
	Sources    routeSources       `json:"sources"`
	Pins       map[string]pinJSON `json:"pins"`
	Ends       string             `json:"ends"` // the claude candidate's account; "" when no claude hop
}

// pinJSON is one agent's routing pins; active is false when the agent has no record profile.
type pinJSON struct {
	Profile string `json:"profile"`
	Model   string `json:"model"`
	Active  bool   `json:"active"`
}

// pinAgents is the routed agents, sorted: the order the text view prints pins in.
var pinAgents = slices.Sorted(slices.Values(providers.RouteAgents))

// routePins maps agent.AgentPinsContext onto the emitted shape.
func routePins(ctx context.Context) (map[string]pinJSON, error) {
	pins, err := agent.AgentPinsContext(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]pinJSON{}
	for a, p := range pins {
		out[a] = pinJSON{Profile: p.Profile, Model: p.Model, Active: !p.Off}
	}
	return out, nil
}

// newRouteJSON maps a pick onto the emitted shape (agent for agent, <provider>·<profile> account keys).
func newRouteJSON(res router.PickResult, src routeSources, pins map[string]pinJSON) routeJSON {
	out := routeJSON{Model: res.Alias, Want: res.Want, Weights: res.Weights, Sources: src,
		Candidates: append([]router.Candidate{}, res.Candidates...), Skipped: res.Skipped, Pins: pins}
	for _, c := range res.Candidates {
		if c.Agent == "claude" {
			out.Ends = c.Account
			break
		}
	}
	return out
}

// writeRoute renders weights, pins, scored candidates, the claude end and skipped gates.
func writeRoute(w io.Writer, res router.PickResult, src routeSources, pins map[string]pinJSON) {
	var ws []string
	for _, d := range router.Dimensions {
		ws = append(ws, fmt.Sprintf("%s=%.2f", d.Name(), res.Weights[d.Name()]))
	}
	fmt.Fprintf(w, "model %s  weights %s (%s)\n", res.Alias, strings.Join(ws, " "), src.Weights)
	printPins(w, pins)
	printCandidates(w, res.Candidates)
	printEnds(w, res)
	printSkipped(w, res.Skipped)
}

// printCandidates prints the scored candidate table.
func printCandidates(w io.Writer, cands []router.Candidate) {
	if len(cands) == 0 {
		fmt.Fprintln(w, "no agent passes the gates")
		return
	}
	wRun, wModel, wAcct := len("AGENT"), len("MODEL"), len("ACCOUNT")
	for _, c := range cands {
		wRun, wModel, wAcct = max(wRun, len(c.Agent)), max(wModel, len(c.Model)), max(wAcct, len(c.Account))
	}
	fmt.Fprintf(w, "%-3s %-*s %-*s %-6s %-*s %-8s %6s %8s %6s\n", "#", wRun, "AGENT", wModel, "MODEL", "EFFORT",
		wAcct, "ACCOUNT", "STATE", "PRICE", "HEADROOM", "TOTAL")
	for i, c := range cands {
		fmt.Fprintf(w, "%-3d %-*s %-*s %-6s %-*s %-8s %6.2f %8.2f %6.2f\n", i+1, wRun, c.Agent, wModel, c.Model,
			cmp.Or(c.Effort, "-"), wAcct, c.Account, c.State, c.Scores["price"], c.Scores["headroom"], c.Total)
	}
}

// printSkipped prints each skipped agent with its gate and reason.
func printSkipped(w io.Writer, skipped []router.Skip) {
	if len(skipped) == 0 {
		return
	}
	wSkip, wGate := len("SKIP"), len("GATE")
	for _, s := range skipped {
		wSkip, wGate = max(wSkip, len(s.Agent)), max(wGate, len(s.Gate))
	}
	fmt.Fprintf(w, "%-*s %-*s %s\n", wSkip, "SKIP", wGate, "GATE", "REASON")
	for _, s := range skipped {
		fmt.Fprintf(w, "%-*s %-*s %s\n", wSkip, s.Agent, wGate, s.Gate, s.Reason)
	}
}

// printPins prints each agent's profile[/model] pin (off, or - when unset), wrapped at 80 cols under a 7-space indent.
func printPins(w io.Writer, pins map[string]pinJSON) {
	line, n := "pins   ", 0
	for _, a := range pinAgents {
		tok := a + "=" + cmp.Or(pins[a].Profile, "-")
		if pins[a].Model != "" {
			tok += "/" + pins[a].Model
		}
		if !pins[a].Active {
			tok = a + "=off"
		}
		if n > 0 && len(line)+1+len(tok) > 80 {
			fmt.Fprintln(w, line)
			line, n = "       ", 0
		}
		if n > 0 {
			line += " "
		}
		line, n = line+tok, n+1
	}
	fmt.Fprintln(w, line)
}

// printEnds names where the chain ends: the claude hop's account and model, or why there is none.
func printEnds(w io.Writer, res router.PickResult) {
	for _, c := range res.Candidates {
		if c.Agent == "claude" {
			fmt.Fprintf(w, "ends at claude on %s (%s)\n", c.Account, c.Model)
			return
		}
	}
	for _, s := range res.Skipped {
		if s.Agent == "claude" {
			fmt.Fprintf(w, "no claude hop: %s\n", s.Reason)
			return
		}
	}
	fmt.Fprintln(w, "no claude hop (--fallback agents|none)")
}

// gatewaySpec describes completion for the gateway command.
func gatewaySpec() *helptext.Node {
	fs, _, _, _ := gatewayFlags()
	proxy, _ := proxyFlags()
	jevfs, _ := jevFlags()
	return &helptext.Node{Flags: helptext.FlagsOf(fs, map[string]func() []string{
		"model":    func() []string { return router.Aliases },
		"agent":    func() []string { return router.TableAgents },
		"fallback": func() []string { return route.FallbackModes },
	}), Sub: map[string]*helptext.Node{"proxy": {Flags: helptext.FlagsOf(proxy, nil)},
		"jev": {Flags: helptext.FlagsOf(jevfs, nil)},
		"resolve": {Args: []func() []string{agent.RosterNames}, Flags: []helptext.Flag{helptext.Plain("model"), helptext.Plain("profile"), helptext.Plain("provider"),
			helptext.Plain("overlay"), helptext.Plain("task"), helptext.ValuedFlag("fallback", func() []string { return route.FallbackModes }), helptext.BoolFlag("tools"), helptext.BoolFlag("all-profiles"), helptext.BoolFlag("live"), helptext.CompletionFormatFlag()}}}}
}

// gatewayStop is proxy.Stop; tests stub it so no live pid is signalled.
var gatewayStop = proxy.Stop

// proxyRestart stops the proxy if running, starts it, and prints its base URL.
func proxyRestart(ctx context.Context) int {
	stoppedCode := 0
	if st, err := gatewayStop(ctx); err == nil {
		stoppedCode = sayCode("proxy: stopped pid %d\n", st.PID)
	} else if !errors.Is(err, proxy.ErrNotRunning) {
		return helptext.Fail("gateway proxy: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second) // after stop: its drain wait may run 35s on its own
	defer cancel()
	base, err := proxy.Ensure(ctx)
	if err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	if code := sayCode("%s\n", base); code != 0 {
		return code
	}
	return stoppedCode
}

// sayCode prints one stdout line; a failed write is an error exit, never a silent 0.
func sayCode(format string, a ...any) int {
	if err := stdoutf("gateway proxy: write output", format, a...); err != nil {
		return helptext.Fail("%v", err)
	}
	return 0
}

// proxyStopHold stops the proxy and holds off watchdog restarts until the next start.
func proxyStopHold(ctx context.Context) int {
	if err := proxy.Hold(); err != nil {
		return helptext.Fail("gateway proxy: hold: %v", err)
	}
	n, serr := proxy.StopDetached()
	if n > 0 {
		if code := sayCode("proxy: stopped %d standing proxies\n", n); code != 0 {
			return code
		}
	}
	st, err := gatewayStop(ctx)
	if errors.Is(err, proxy.ErrNotRunning) {
		err = nil
		if serr == nil {
			return sayCode("proxy: not running\n")
		}
	}
	if err = errors.Join(serr, err); err != nil {
		return helptext.Fail("gateway proxy: %v", err)
	}
	return sayCode("proxy: stopped pid %d\n", st.PID)
}
