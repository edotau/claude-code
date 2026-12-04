package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/remote/egress"
	"github.com/edotau/claude-code/internal/remote/network/remote"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// IsTerminal is the TTY check, a seam tests swap.
var IsTerminal = proc.IsTerminal

// ParseArgs strips harness flags from args (the first "--" ends them) and refuses a --keep-env name ask would refuse.
func ParseArgs(args []string, claude bool) (LaunchOptions, []string, error) {
	o, rest, err := parseLaunchFlags(args, claude)
	if err != nil {
		return o, nil, err
	}
	if _, err := agentconfig.FlagOverlay(nil, o.KeepEnv); err != nil { // names only: never a value
		return LaunchOptions{}, nil, err
	}
	if strings.Contains(o.Provider, ":") || route.ColonForm(o.Overlay) {
		return LaunchOptions{}, nil, &UsageError{Msg: "the provider:profile form is not accepted: use --profile N or --overlay '{\"provider\":\"P\",\"profile\":\"N\"}'"}
	}
	err = o.foldOverlay()
	return o, rest, modelSpecUsage(o.Model, err)
}

func parseLaunchFlags(args []string, claude bool) (LaunchOptions, []string, error) {
	var o LaunchOptions
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := strings.Cut(a, "=")
		switch {
		case a == "--":
			rest = append(rest, args[i+1:]...)
			i = len(args)
		case a == "--direct" && !claude:
			o.Direct = true
		case a == "--print-env":
			o.PrintEnv = true
		default:
			setter := o.launchFlagSetter(name, claude)
			if setter == nil {
				rest = append(rest, a)
				continue
			}
			if !hasVal {
				i++
				if i == len(args) {
					return o, nil, fmt.Errorf("%s needs a value", name)
				}
				val = args[i]
			}
			setter(val)
		}
	}
	return o, rest, nil
}

// modelSpecUsage is err, else model's <profile>:<model> refusal (typed or --overlay); a prefix one is usage (exit 2).
func modelSpecUsage(model string, err error) error {
	if err == nil {
		err = providers.CheckModelShared(model)
	}
	if errors.Is(err, providers.ErrModelSpec) {
		return &UsageError{Msg: err.Error(), Err: err} // never a native fallback
	}
	return err
}

// UsageError is a launch refusal the CLI reports verbatim with exit 2; Err, when set, is the refusal it carries.
type UsageError struct {
	Msg string
	Err error
}

func (e *UsageError) Error() string { return e.Msg }

func (e *UsageError) Unwrap() error { return e.Err }

// modelUsage is a route refusal as a launch usage error: a prefix refusal as is, else naming the typed --model.
func modelUsage(model string, err error) *UsageError {
	if pe, ok := errors.AsType[*providers.PrefixError](err); ok {
		return &UsageError{Msg: pe.Error(), Err: pe}
	}
	return &UsageError{Msg: "--model " + model + ": " + strings.TrimPrefix(err.Error(), ErrModelRoute.Error()+": ")}
}

// refusePinnedPrefix refuses an untyped launch whose model pin (shell or vault env, record) is <profile>:<model> (D6).
func refusePinnedPrefix(ctx context.Context, name string, o LaunchOptions) error {
	if o.Model != "" {
		return nil // a typed model outranks every pin
	}
	shell, env := providers.EnvModel(ctx, name)
	for _, src := range [][2]string{
		{"env " + env, shell},
		{"vault env " + env, providers.CustomEnv()[env]}, // merged into the child after resolution: checked here
		{name + " record model", vault.GetAgentRecord(name).Model},
	} {
		if err := providers.CheckModelShared(src[1]); err != nil {
			return &UsageError{Msg: src[0] + ": " + err.Error(), Err: err}
		}
	}
	return nil
}

// SessionSelection loads the registry; a Claude launch (session) routes --model through ResolveModel, else the pins.
func SessionSelection(o LaunchOptions, session bool) (*providers.Registry, providers.Selection, error) {
	reg, err := providers.Load()
	if err != nil {
		return nil, providers.Selection{}, err
	}
	if o.Model == "" || !session { // an external launch routed o.Model already (routeLaunch) and sets it on its target
		sel, err := providers.Select(reg, o.Provider)
		return reg, sel, err
	}
	r, err := launchRoute(context.Background(), reg, agentid.Claude, o)
	if err != nil {
		return nil, providers.Selection{}, err
	}
	sel, err := providers.Select(reg, r.Profile)
	if err != nil {
		return nil, providers.Selection{}, err
	}
	applyRoute(&sel, r, o, session)
	return reg, sel, nil
}

// launchRoute is ResolveRun for an interactive launch: o.Provider is the typed --profile, the agent pin the rest.
func launchRoute(ctx context.Context, reg *providers.Registry, name string, o LaunchOptions) (ModelRoute, error) {
	q := QueryFor(valuesContext(ctx, o.Values), ModelQuery{
		Agent: name, Model: o.Model, Route: o.Route,
		Provider: o.Route.Provider, Profile: cmp.Or(o.Provider, o.Route.Profile),
		Account: o.Route.Account, Identity: o.Route.Identity,
	})
	q.Session = "" // a launch has no session lead: the pin decides
	if err := refuseOwnAuto(q.Agent, q.Model); err != nil {
		return ModelRoute{}, err
	}
	resolve := ResolveRun
	if ownConnectorQuery(q) {
		resolve = func(reg *providers.Registry, q ModelQuery, now time.Time) (ModelRoute, error) {
			return ResolveModel(reg, q.Route, q.Model, q, now) // a launch checks an own-plan model against the row; only a run reports it unrouted
		}
	}
	r, err := resolve(reg, q, time.Now())
	if errors.Is(err, ErrModelRoute) {
		return r, modelUsage(o.Model, err)
	}
	return r, err
}

// applyRoute points sel's main alias at r: a bare alias keeps that alias's resolution, else the spelled model.
func applyRoute(sel *providers.Selection, r ModelRoute, o LaunchOptions, session bool) {
	dst := models.Opus
	if session {
		dst = MainAlias(o)
	}
	if t, ok := sel.Aliases[r.Alias]; ok && r.Alias != "" && strings.ToLower(strings.TrimSpace(o.Model)) == r.Alias {
		sel.Aliases[dst] = t // bare alias, e.g. opus or ultra:opus
		return
	}
	sel.Aliases[dst] = providers.Target{Provider: sel.Provider, Model: r.Model, ContextTokens: r.ContextTokens}
}

// MainAlias is the alias whose model is the launch's main model: the one --model names, else the verb's, else opus.
func MainAlias(o LaunchOptions) string {
	if a := ModelAlias(o.Model); a != "" {
		return a
	}
	return cmp.Or(o.Alias, models.Opus)
}

// ModelAlias is the Claude family alias a model names (alias or catalog id), "" when none.
func ModelAlias(s string) string {
	if name := strings.ToLower(models.Strip1M(strings.TrimSpace(s))); slices.Contains(models.AliasNames, name) {
		return name
	}
	canonical, _, ok := models.Resolve(strings.TrimSpace(s))
	if !ok {
		return ""
	}
	if f, _, _, ok := models.ParseClaudeID(canonical); ok && slices.Contains(models.AliasNames, f) {
		return f
	}
	return ""
}

// IsHeadless reports a `claude -p`/`--print` run, the only launch that carries the setup-token.
func IsHeadless(args []string) bool {
	return slices.Contains(args, "-p") || slices.Contains(args, "--print")
}

// ParseLaunchArgs refuses a removed flag (with its hint) before ParseArgs strips the harness flags.
func ParseLaunchArgs(args []string, claude bool) (LaunchOptions, []string, error) {
	if err := helptext.RemovedFlagHint(args); err != nil {
		return LaunchOptions{}, nil, err
	}
	return ParseArgs(args, claude)
}

// RunPlan applies the launch overlay to plan, then prints it (--print-env) or execs it; a *UsageError exits 2.
func RunPlan(name string, plan Plan, opts LaunchOptions, err error) int {
	plan.Agent, plan.Unit = name, cmp.Or(plan.Unit, opts.Route)
	if opts.Values == nil {
		opts.Values = plan.Values
	}
	if usage, ok := errors.AsType[*UsageError](err); ok {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if err != nil {
		return helptext.Fail("%v", err)
	}
	if form := cloudForm(name, plan.Argv); form != "" {
		return helptext.Fail("%s sends the repo to the vendor's cloud: use %s", name, form)
	}
	ov, oerr := launchOverlay(opts)
	if oerr == nil {
		oerr = plan.checkOverlay(ov) // a launch-owned route name is refused, not silently overridden
	}
	if oerr != nil {
		fmt.Fprintln(os.Stderr, "claude-code:", oerr)
		return 2
	}
	plan = plan.withOverlay(ov)
	if opts.PrintEnv {
		plan.Print(os.Stdout)
		if agentconfig.OverlayDebugOn() {
			plan.recordEnv() // dry exec: the env Exec would hand the child
		}
		return 0
	}
	if s, ok := SchemaFor(name).Eng().(LaunchStarter); ok {
		plan.Start = s.StartLaunch
	}
	return helptext.Fail("exec %s: %v", plan.Binary, plan.Exec())
}

// launchOverlay is --overlay, else $COWORKER_OVERLAY; --print-env keeps vault refs unresolved (names, never values).
func launchOverlay(opts LaunchOptions) (agentconfig.Resolved, error) {
	o, err := agentconfig.LoadOverlayContext(valuesContext(context.Background(), opts.Values), opts.Overlay, os.Stdin)
	if err != nil {
		return agentconfig.Resolved{}, err
	}
	dropped := dropDispatchKeys(&o)
	if opts.Overlay == "" { // inherited, not typed: the parent's route is not this launch's; the fence still binds at mint
		o.Endpoint, o.Provider, o.Profile, o.Identity, o.Account, o.Model, o.Effort = "", "", "", "", "", "", ""
	} else if len(dropped) > 0 { // a convention, not a rule: a key this launch cannot use is skipped, never fatal
		fmt.Fprintf(os.Stderr, "claude-code: overlay %s: not used by an interactive launch\n", strings.Join(dropped, ", "))
	}
	if opts.PrintEnv {
		return agentconfig.Resolved{Set: o.Set, Unset: o.Unset, Keep: o.Keep}, nil
	}
	return agentconfig.ResolveOverlay(o)
}

// dropDispatchKeys clears the keys only agents dispatch and gateway use, returning their names; route and model fold.
func dropDispatchKeys(o *agentconfig.Overlay) []string {
	var names []string
	for _, k := range []struct {
		name string
		set  bool
	}{{"fallback", o.Fallback != ""}, {"tokenCommand", o.TokenCommand != nil}, {"codexNetwork", o.CodexNetwork},
		{"cloud", o.Cloud}, {"budgetUSD", o.BudgetUSD != nil}, {"budgetCredits", o.BudgetCredits != nil}} {
		if k.set {
			names = append(names, k.name)
		}
	}
	o.Fallback, o.TokenCommand, o.CodexNetwork, o.Cloud, o.BudgetUSD, o.BudgetCredits = "", nil, false, false, nil, nil
	return names
}

// foldOverlay inlines a --overlay once (stdin reads once) and lets its route and model fill what no flag typed.
func (o *LaunchOptions) foldOverlay() error {
	if o.Overlay == "" {
		return nil
	}
	ov, err := agentconfig.LoadOverlayContext(context.Background(), o.Overlay, os.Stdin)
	if err != nil {
		return err
	}
	o.Overlay = cmp.Or(ov.Doc(), "{}") // an explicit empty document must not fall back to the inherited overlay
	if name := o.givenTwice(ov); name != "" {
		return fmt.Errorf("--%s conflicts with its --overlay key: give it once, or the same value", name)
	}
	o.foldModel(ov)
	if r := ov.Route(); o.Provider == "" && !r.IsZero() { // route comes whole from one source; typed --profile wins
		o.foldRoute(r)
	}
	return nil
}

// givenTwice names the first launch flag whose --overlay key holds another value; an equal pair is one setting.
func (o *LaunchOptions) givenTwice(ov agentconfig.Overlay) string {
	for _, c := range []struct {
		name       string
		flag, keys bool
		same       bool
	}{
		{"profile", o.ProfileFlag && o.Provider != "", ov.Provider != "" || ov.Profile != "", ov.Profile == o.Provider},
		{"model", o.ModelFlag && o.Model != "", ov.Model != "", ov.Model == o.Model}, // --model= is unset, not a value
		{"direct", o.Direct, ov.Endpoint != "", ov.Endpoint == EndpointDirect},
		{"keep-env", len(o.KeepEnv) > 0, len(ov.Keep) > 0, slices.Equal(slices.Sorted(slices.Values(o.KeepEnv)),
			slices.Sorted(slices.Values(ov.Keep)))},
	} {
		if c.flag && c.keys && !c.same {
			return c.name
		}
	}
	return ""
}

// foldModel fills an unset launch model from the overlay without overwriting a typed flag.
func (o *LaunchOptions) foldModel(ov agentconfig.Overlay) {
	if o.Model == "" && ov.Model != "" {
		o.Model = ov.Model
	}
}

// foldRoute takes the overlay's route whole and defaults the model its provider or pool implies.
func (o *LaunchOptions) foldRoute(r route.Route) {
	o.Route = r
	o.Provider = r.Profile
	if r.Profile == poolName || (r.Provider == providers.GroupDatabricks && r.Profile == "") {
		o.Model = cmp.Or(o.Model, AutoModel)
	} else if r.Provider != "" && r.Profile == "" {
		o.Model = cmp.Or(o.Model, models.Opus)
	}
}

// LaunchPlan resolves `claude-code <agent>`: the opus target via Configure, else the agent's own login.
func LaunchPlan(ctx context.Context, name string, o LaunchOptions, args []string) (Plan, error) {
	ctx, o.Values = RunValues(ctx, o.Values)
	ctx = context.WithValue(ctx, launchDryKey{}, o.PrintEnv)
	plan, err := cliPlan(ctx, name, o, args)
	plan.Values = o.Values.Merge(nil)
	plan.Keep, plan.CLI = o.KeepEnv, true
	return plan, err
}

// withFlagModel re-adds the --model ParseArgs consumed, so the registry selects flag > pin > default.
func withFlagModel(args []string, model string) []string {
	if model == "" {
		return args
	}
	return append([]string{"--model", model}, args...)
}

// checkedLaunchArgs is the engine's launch args, refused when a passthrough --model names a profile.
func checkedLaunchArgs(spec Schema, file string, args []string) ([]string, error) {
	args, err := spec.Eng().LaunchArgs(file, args)
	if err != nil {
		return nil, err
	}
	return args, passthroughModelUsage(args)
}

// passthroughModelUsage refuses a <profile>:<model> in a --model that rode after "--" past ParseArgs (usage, exit 2).
func passthroughModelUsage(args []string) error {
	for i, a := range args {
		model, ok := strings.CutPrefix(a, "--model=")
		if a == "--model" && i+1 < len(args) {
			model, ok = args[i+1], true
		}
		if ok {
			if err := modelSpecUsage(model, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func cliSpec(ctx context.Context, name string, o LaunchOptions) (context.Context, Schema, error) {
	if err := refuseDirectContext(ctx, o.Direct); err != nil {
		return ctx, Schema{}, err
	}
	if o.Direct {
		ctx = WithDirect(ctx)
	}
	spec, ok := LookupSchema(name)
	if !ok || !spec.External() {
		return ctx, Schema{}, fmt.Errorf("unknown agent %q (%s)", name, strings.Join(DefaultAgents, "|"))
	}
	return ctx, spec, nil
}

// profileHintOr is the engine's profile hint for a failed session selection, else err itself.
func profileHintOr(spec Schema, o LaunchOptions, err error) error {
	if hint := spec.Eng().ProfileHint(o); hint != nil {
		return hint
	}
	return err
}

// ApplyLaunchOverlay applies --overlay and typed launch flags through ApplyOverlay, updating ctx and o.
func ApplyLaunchOverlay(ctx context.Context, reg *providers.Registry, o *LaunchOptions, claude bool) (context.Context, error) {
	if o.Overlay == "" && !o.ProfileFlag && !o.ModelFlag && !o.Direct {
		return ctx, nil
	}
	var typed agentconfig.Overlay
	if o.Overlay != "" {
		var err error
		if typed, err = agentconfig.LoadOverlayContext(valuesContext(ctx, o.Values), o.Overlay, os.Stdin); err != nil {
			return ctx, &UsageError{Msg: err.Error(), Err: err}
		}
	}
	flags, flagKeys := launchFlagOverlay(reg, *o)
	if name := profileConflict(reg, *o, typed); name != "" {
		msg := "--profile " + name + " conflicts with its --overlay key: give it once, or the same value"
		return ctx, &UsageError{Msg: msg}
	}
	eff, _, err := agentconfig.ApplyOverlay(reg, flagKeys, flags, typed, agentconfig.Overlay{})
	if err != nil {
		return ctx, &UsageError{Msg: err.Error(), Err: err}
	}
	return applyLaunchFields(ctx, reg, o, eff, claude)
}

// profileConflict names a typed --profile whose overlay pins the same profile to another provider; "" when one setting.
func profileConflict(reg *providers.Registry, o LaunchOptions, typed agentconfig.Overlay) string {
	if !o.ProfileFlag || typed.Provider == "" || typed.Profile != o.Provider {
		return ""
	}
	if row := reg.Row(o.Provider); row != nil && row.Provider != typed.Provider {
		return o.Provider
	}
	return ""
}

func launchFlagOverlay(reg *providers.Registry, o LaunchOptions) (agentconfig.Overlay, []string) {
	var flags agentconfig.Overlay
	var keys []string
	if o.ProfileFlag || o.Direct {
		keys = append(keys, "unit")
		flags.Profile = o.Provider
		if row := reg.Row(o.Provider); row != nil {
			flags.Provider = row.Provider
		}
		if o.Direct {
			flags.Endpoint = EndpointDirect
		}
	}
	if o.ModelFlag {
		keys = append(keys, "model")
		flags.Model = o.Model
	}
	return flags, keys
}

func applyLaunchFields(ctx context.Context, reg *providers.Registry, o *LaunchOptions, eff agentconfig.Overlay, claude bool) (context.Context, error) {
	if u := eff.Route(); !u.IsZero() {
		var err error
		if ctx, err = applyLaunchRoute(ctx, reg, o, u, claude); err != nil {
			return ctx, err
		}
	}
	if eff.Remote != "" {
		h, err := remote.ResolveAuto(eff.Remote)
		if err == nil {
			err = egress.Valid(h)
		}
		if err != nil {
			return ctx, &UsageError{Msg: "overlay remote: " + err.Error(), Err: err}
		}
		o.Values = o.Values.With(egress.EnvHost, h)
		ctx = proc.WithValues(ctx, o.Values)
	}
	o.foldModel(eff)
	return ctx, nil
}

func applyLaunchRoute(ctx context.Context, reg *providers.Registry, o *LaunchOptions, u route.Route, claude bool) (context.Context, error) {
	if err := o.applyLaunchProfile(reg, u); err != nil {
		return ctx, err
	}
	if u.Endpoint != "" {
		if claude && u.Endpoint == EndpointDirect {
			return ctx, &UsageError{Msg: "overlay endpoint direct applies to external agents, not claude"}
		}
		ctx, o.Direct = WithEndpoint(ctx, u.Endpoint), u.Endpoint == EndpointDirect
	}
	if id := providers.UserIdentity(u.Identity); id != "" && providers.IdentityFrom(ctx) == "" {
		ctx = providers.WithIdentity(ctx, id)
	}
	return ctx, nil
}

func (o *LaunchOptions) applyLaunchProfile(reg *providers.Registry, u route.Route) error {
	o.Route = u
	if u.Account != "" && (u.Profile == "" || u.Profile == route.AutoArm) {
		row := accountRow(reg, u.Account)
		if row == nil || (u.Provider != "" && row.Provider != u.Provider) {
			return &UsageError{Msg: fmt.Sprintf("overlay account %s: no matching provider row", u.Account)}
		}
		o.Provider, o.Route.Profile = row.Name, row.Name
	} else if u.Profile != "" {
		o.Provider = u.Profile
	}
	return nil
}

func cliPlan(ctx context.Context, name string, o LaunchOptions, args []string) (Plan, error) {
	if agentid.Routing(name).NoOwnLogin { // fail closed: such an agent runs only as a guarded dispatch
		return Plan{}, &UsageError{Msg: name + " has no interactive launch; dispatch with `claude-code agents dispatch --agent " + name + "`"}
	}
	ctx, spec, err := cliSpec(ctx, name, o)
	if err != nil {
		return Plan{}, err
	}
	if authArgs(args) {
		return plainPlan(spec, args) // signing in needs no model route; resolving one first blocks the very login it needs
	}
	if reg, rerr := providers.Load(); rerr == nil {
		if ctx, err = ApplyLaunchOverlay(ctx, reg, &o, false); err != nil {
			return Plan{}, err
		}
	}
	args, err = checkedLaunchArgs(spec, o.File, args)
	if err != nil {
		return Plan{}, err
	}
	return cliRoutedPlan(ctx, spec, name, o, args)
}

func cliRoutedPlan(ctx context.Context, spec Schema, name string, o LaunchOptions, args []string) (Plan, error) {
	o, own, autoProvider, err := routeTyped(ctx, name, o)
	if err != nil {
		return Plan{}, err
	}
	if autoProvider != "" {
		ctx = WithAutoFailover(ctx, autoProvider)
	}
	flagModel := o.Model // the spelled flag alone; the agent's model pin is applied after the target resolves
	if own {
		return ownLoginPlan(spec, withFlagModel(args, flagModel), "", ownLoginNoteShown(o, args))
	}
	o, err = launchProfile(name, o)
	if err != nil {
		return Plan{}, err
	}
	reg, sel, err := SessionSelection(o, false)
	if err != nil {
		return Plan{}, profileHintOr(spec, o, err)
	}
	plan, err := cliLaunch(ctx, spec, name, o, args, flagModel, reg, sel)
	plan.Unit = o.Route // resolved by the overlay and flags here; the caller's copy predates them
	return plan, err
}

// routeTyped resolves the typed --model once; every launch below spells from that route.
func routeTyped(ctx context.Context, name string, o LaunchOptions) (_ LaunchOptions, own bool, autoProvider string, err error) {
	if err := refusePinnedPrefix(ctx, name, o); err != nil || o.Model == "" {
		return o, false, "", err
	}
	return routeLaunch(ctx, name, o)
}

// routeLaunch resolves o.Model into the row and wire id the launch runs; own is true on the agent's own sign-in.
func routeLaunch(ctx context.Context, name string, o LaunchOptions) (_ LaunchOptions, own bool, autoProvider string, _ error) {
	reg, err := providers.Load()
	if err != nil {
		return o, false, "", err
	}
	r, err := launchRoute(ctx, reg, name, o)
	if err != nil {
		return o, false, "", err
	}
	o.Model, o.Provider = r.Model, r.Profile
	if r.Effort != "" && agentid.Routing(name).EffortSuffix {
		o.Model += "-" + r.Effort // gemini reads its effort off the id's suffix
	}
	if r.Dialect == "own-login" {
		o.Provider = ""
	}
	if r.Source == "pool" {
		autoProvider = r.Provider
	}
	return o, r.Dialect == "own-login", autoProvider, nil
}

// cliLaunch resolves the target for a selected profile and builds the registry, configured or own-login plan.
func cliLaunch(ctx context.Context, spec Schema, name string, o LaunchOptions, args []string, flagModel string,
	reg *providers.Registry, sel providers.Selection) (Plan, error) {
	// --profile or the agent profile pin is explicit: the session pin is the default, not a per-agent choice.
	explicit := o.Provider != ""
	target, note, err := cliTarget(ctx, spec, name, reg, sel, explicit, flagModel)
	showOwnLoginNote := ownLoginNoteShown(o, args)
	if errors.Is(err, ErrOwnLogin) {
		return ownLoginPlan(spec, withFlagModel(args, flagModel), note, showOwnLoginNote)
	}
	if err != nil {
		return Plan{}, err
	}
	if spec.Eng().NativeRegistry(ctx, target) {
		rargs := append([]string{"--"}, args...)
		if flagModel != "" {
			rargs = append([]string{"--model", flagModel, "--"}, args...)
		}
		plan, err := registryPlan(ctx, spec, reg, target, note, rargs, o.PrintEnv)
		plan.Profile = o.Provider
		return plan, err
	}
	env, prefix, err := spec.Configure(ctx, target)
	if errors.Is(err, ErrOwnLogin) {
		// The agent's own login (opencode on Copilot) picks the model itself: plain launch, not a failure.
		return ownLoginPlan(spec, withFlagModel(args, flagModel), note, showOwnLoginNote)
	}
	if note != "" {
		fmt.Fprintln(NoticeOut, note)
	}
	if err != nil {
		return configureFailed(ctx, spec, name, o, args, flagModel, err)
	}
	return finishPlan(spec, o, args, env, prefix)
}

// ownLoginNoteShown: an own-login note is only worth a line on an interactive launch or --print-env.
func ownLoginNoteShown(o LaunchOptions, args []string) bool {
	return o.PrintEnv || (IsTerminal(os.Stderr) && interactiveArgs(args)) // `opencode --version` stays quiet
}

// ownLoginPlan is the plain launch of an agent that signs in itself, printing note when show.
func ownLoginPlan(spec Schema, args []string, note string, show bool) (Plan, error) {
	plan, err := plainPlan(spec, args)
	if err != nil {
		return Plan{}, err
	}
	if show && note != "" {
		fmt.Fprintln(NoticeOut, note)
	}
	return plan, nil
}

// configureFailed offers configure once to a human at a terminal, then retries or falls back to a passthrough launch.
func configureFailed(ctx context.Context, spec Schema, name string, o LaunchOptions, args []string, flagModel string, err error) (Plan, error) {
	reason := err
	if hint := spec.CLI.ConfigureHint; hint != "" && !strings.Contains(err.Error(), hint) {
		reason = fmt.Errorf("%w; %s", err, hint)
	}
	var env, prefix []string
	// A human at a terminal is offered configure once; a yes re-resolves on the new state.
	if OfferConfigure != nil && !o.PrintEnv && OfferConfigure(name, reason) {
		env, prefix, err = retryConfigure(ctx, spec, name, o, flagModel)
	}
	plainArgs := withFlagModel(args, flagModel) // the plain CLI takes --model itself; the routed plan does not
	if errors.Is(err, ErrOwnLogin) {
		return plainPlan(spec, plainArgs)
	}
	if usage, ok := errors.AsType[*UsageError](err); ok {
		return Plan{}, usage // a typed refusal exits 2, never a "sign in" passthrough
	}
	if err != nil {
		if o.Provider != "" {
			return Plan{}, reason
		}
		return passthrough(spec, name, reason, plainArgs)
	}
	return finishPlan(spec, o, args, env, prefix)
}

// finishPlan locates the agent binary and assembles the configured launch.
func finishPlan(spec Schema, o LaunchOptions, args, env, prefix []string) (Plan, error) {
	bin, err := lookPath(spec.CLI.Binary)
	if err != nil {
		return Plan{}, err
	}
	return Plan{Binary: bin, Set: proc.ValuesFromEnv(env), Argv: append(prefix, args...), Profile: o.Provider}, nil
}

// cliTarget resolves spec's target, then sets the routed model, else the agent's pin, on it.
func cliTarget(ctx context.Context, spec Schema, name string, reg *providers.Registry, sel providers.Selection, explicit bool, flagModel string) (providers.Target, string, error) {
	target, note, err := spec.ResolveTarget(ctx, RunOptions{}, reg, sel, explicit)
	if err != nil {
		return target, note, err
	}
	if flagModel != "" {
		target.Model = flagModel
		return target, note, nil
	}
	if name == "gemini" {
		target, err := geminiGatewayTarget(ctx, name, target)
		return target, note, err
	}
	target, modelNote, err := spec.routedModel(ctx, RunOptions{}, target, false)
	return target, joinNotes(note, modelNote), err
}

// geminiGatewayTarget scrubs a first-party pin that does not fit Databricks and resolves a served Gemini model.
func geminiGatewayTarget(ctx context.Context, name string, target providers.Target) (providers.Target, error) {
	gateway := GeminiGatewayRow(target.Provider)
	now := time.Now()
	if gateway && !agyServes(target, now) {
		if m := databricksGeminiModel(target.Provider, now); m != "" {
			target.Model = m
		}
	}
	target = PinnedTarget(ctx, name, target)
	if gateway && agentModelPinContext(ctx, name) != "" && !recordPinElsewhere(ctx, name, target) {
		pin := router.SpellServed(target.Provider, agentModelPinContext(ctx, name), now) // PinnedTarget skips an unserved pin
		if _, err := AcceptModel(name, target.Provider, pin, now); err != nil {
			return target, err
		}
	}
	return target, nil
}

// agyServes: the resolved model is a Gemini id that fits; typed ids return earlier in cliTarget.
func agyServes(target providers.Target, now time.Time) bool {
	return models.FamilyKind(target.Model) == models.FamilyGemini && !router.PinMisfit(target.Provider, target.Model, now)
}

// databricksGeminiModel is agy's default on p: a Gemini tier pick or PickerOK Gemini id, else first PickerOK id.
func databricksGeminiModel(p *providers.Provider, now time.Time) string {
	for _, alias := range []string{models.Opus, models.Sonnet, models.Haiku} {
		if m := router.DatabricksModel("gemini", alias, p); m != "" {
			return m
		}
	}
	reg := &providers.Registry{Providers: map[string]*providers.Provider{p.Name: p}}
	entries, _ := catalog.Inventory(context.Background(), reg, catalog.Query{
		Profiles: []string{p.Name}, Source: catalog.SourceServedCache, Now: now,
	})
	return pickGeminiEntry(p, entries, now)
}

func pickGeminiEntry(p *providers.Provider, entries []catalog.ModelEntry, now time.Time) string {
	first := ""
	for _, e := range entries {
		if !e.Fresh || e.State != catalog.StateReady || e.Dropped || e.ProbeFailed() {
			continue
		}
		d, err := AgyGatewayDialect(p, e.ModelID, now)
		if err != nil {
			continue
		}
		if d == providers.ProtocolGemini {
			return e.ModelID
		}
		if first == "" {
			first = e.ModelID
		}
	}
	return first
}

// launchProfile resolves the profile: --profile (passed through untouched), else the agent pin.
func launchProfile(name string, o LaunchOptions) (LaunchOptions, error) {
	if o.Provider != "" {
		return o, nil
	}
	recs, err := vault.ReadAgentRecords([]string{name})
	if err != nil {
		return LaunchOptions{}, err
	}
	o.Provider, err = pinRoute(name, pinProfile(recs[name]))
	return o, err
}

// pinRoute preserves registry profiles, including own logins; non-registry pins launch on the native CLI.
func pinRoute(name string, pin string) (string, error) {
	if pin == "" {
		return "", nil
	}
	reg, err := providers.Load()
	if err != nil {
		return "", err
	}
	if err := ValidAgentPin(reg, name, pin); err != nil {
		return "", err
	}
	if reg.Providers[pin] == nil {
		return "", nil
	}
	return pin, nil
}

// registryPlan is the launch on a CLI native model registry (copilot on Databricks); it fails closed, no passthrough.
func registryPlan(
	ctx context.Context, spec Schema, reg *providers.Registry, t providers.Target, note string, args []string,
	dry bool,
) (Plan, error) {
	if note != "" {
		fmt.Fprintln(NoticeOut, note)
	}
	cr, err := spec.Eng().RegistryLaunch(ctx, reg, t, args, dry)
	if err != nil {
		return Plan{}, err
	}
	bin, err := lookPath(spec.CLI.Binary)
	if err != nil {
		return Plan{}, err
	}
	lenv, lprefix := spec.LaunchSpec()
	fmt.Fprintln(NoticeOut, cr.Banner)
	return Plan{
		Binary: bin, Set: proc.ValuesFromEnv(append(lenv, cr.Env...)), Unset: cr.Unset, Warnings: cr.Warnings,
		Files: cr.Files,
		Argv:  append(append(lprefix, cr.Argv...), cr.Args...),
	}, nil
}

// retryConfigure re-resolves the target after configure, applying the agent's model pin as cliLaunch does.
func retryConfigure(ctx context.Context, spec Schema, name string, o LaunchOptions, flagModel string) ([]string, []string, error) {
	reg, sel, err := SessionSelection(o, false)
	if err != nil {
		return nil, nil, err
	}
	target, note, err := cliTarget(ctx, spec, name, reg, sel, o.Provider != "", flagModel)
	if err != nil {
		return nil, nil, err
	}
	if note != "" {
		fmt.Fprintln(NoticeOut, note)
	}
	return spec.Configure(ctx, target)
}

// authArgs reports an agent's own sign-in subcommand: codex/copilot login|logout, gemini/opencode auth.
func authArgs(args []string) bool {
	return len(args) > 0 && (args[0] == "login" || args[0] == "logout" || args[0] == "auth")
}

// WantsVersionWarning reports whether a launch of args is an interactive session, the only one that warns on a version.
func WantsVersionWarning(o LaunchOptions, args []string) bool {
	return !o.PrintEnv && !authArgs(args) && interactiveArgs(args)
}

func interactiveArgs(args []string) bool {
	if len(args) > 0 && args[0] == "run" {
		return false
	}
	for _, arg := range args {
		switch arg {
		case "--version", "-v", "-V", "--help", "-h":
			return false
		}
	}
	return true
}

// OfferConfigure is the seam `configure` installs: asked once for an unroutable agent, true re-resolves; nil = none.
var OfferConfigure func(name string, reason error) bool

// passthrough launches the agent own CLI untouched when the harness cannot route it: its own sign-in stays reachable.
func passthrough(spec Schema, name string, reason error, args []string) (Plan, error) {
	plan, err := plainPlan(spec, args)
	if err != nil {
		if usage, ok := errors.AsType[*UsageError](err); ok {
			return Plan{}, usage
		}
		return Plan{}, reason // no CLI to fall back to: the routing error is the whole story
	}
	fmt.Fprintf(NoticeOut, "%v\nlaunching the plain %s CLI on its own login (not routed by claude-code)\n", reason, name)
	return plan, nil
}

// plainPlan is the agent's own CLI on its own login: no routing env, but the agent spec's launch env/args still apply.
func plainPlan(spec Schema, args []string) (Plan, error) {
	opts, _, err := ParseArgs(args, false)
	if err != nil {
		return Plan{}, err
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(opts.Model)), models.DatabricksPrefix) {
		return Plan{}, &UsageError{Msg: spec.Name + ": a databricks- model needs a Databricks --profile; refused on own login"}
	}
	bin, err := lookPath(spec.CLI.Binary)
	if err != nil {
		return Plan{}, err
	}
	var env, prefix []string
	if spec.Name == "copilot" {
		st := spec.launchSettings(providers.Target{Model: opts.Model}, false)
		var notes []string
		var cleanup func()
		env, prefix, notes, cleanup, err = spec.Eng().RenderSettings(context.Background(), st, nil, nil)
		defer cleanup()
		if err != nil {
			return Plan{}, err
		}
		for _, note := range notes {
			fmt.Fprintln(NoticeOut, note)
		}
	} else {
		env, prefix = spec.LaunchSpec()
	}
	return Plan{Binary: bin, Set: proc.ValuesFromEnv(env), Argv: append(prefix, args...)}, nil
}

// lookPath is the seam for resolving an agent binary.
var lookPath = paths.AgentBin

// cloudForm names the gated form of a vendor argv that submits to the vendor's cloud, else "".
func cloudForm(name string, argv []string) string {
	switch {
	case name == "claude" && slices.Contains(argv, "ultrareview"):
		return `claude-code claude review [--base B|--pr N] --overlay '{"cloud":true}'`
	case name == "codex":
		for i := 1; i < len(argv); i++ {
			if argv[i-1] == "cloud" && argv[i] == "exec" {
				return `claude-code codex cloud exec <query> --env ID --overlay '{"cloud":true}'`
			}
		}
	}
	return ""
}
