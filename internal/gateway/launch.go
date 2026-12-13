package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/verb"
)

// launchSpec is one launcher verb: the agent it starts and the provider it is fixed to, if any.
type launchSpec struct {
	verb     string
	agent    route.AgentID
	provider route.ProviderID
	summary  string
}

// NewLaunchVerbs returns the interactive launchers; each runs a vendor CLI on its own login or a resolved route.
func NewLaunchVerbs() []verb.Verb {
	specs := []launchSpec{
		{"agy", route.AgentGemini, "", "start agy (Antigravity CLI) with harness settings and env overlays"},
		{"anthropic", route.AgentClaude, route.ProviderAnthropic, "start Claude Code on Anthropic or an Anthropic profile"},
		{"claude", route.AgentClaude, "", "start Claude Code on its own login or a provider profile"},
		{"codex", route.AgentCodex, "", "start the Codex CLI on its own login or a provider profile"},
		{"copilot", route.AgentCopilot, "", "start the Copilot CLI on its own login or a provider profile"},
		{"gemini", route.AgentGemini, "", "start agy (Gemini) on its own login or a provider profile"},
		{"opencode", route.AgentOpencode, "", "start OpenCode on its own login or a provider profile"},
	}
	verbs := make([]verb.Verb, 0, len(specs))
	for _, s := range specs {
		verbs = append(verbs, verb.Verb{Name: s.verb, Summary: s.summary,
			Run: func(ctx context.Context, args []string, streams verb.IO) int {
				return runLaunchVerb(ctx, s, args, streams)
			}})
	}
	return verbs
}

func runLaunchVerb(ctx context.Context, s launchSpec, args []string, streams verb.IO) int {
	if s.verb == "claude" && len(args) > 0 && args[0] == "--launcher" {
		return runClaudeLauncher(ctx, args[1:], streams)
	}
	if len(args) > 0 && args[0] == "--launcher" {
		name := s.verb
		if name == "gemini" {
			name = "agy" // one shim, bin/agy, serves both verbs
		}
		if v, ok := vendorLaunchers[name]; ok {
			return runVendorLauncher(ctx, name, v, args[1:], streams)
		}
	}
	if s.verb == "anthropic" && len(args) > 0 && args[0] == "science" {
		return runScience(ctx, args[1:], streams)
	}
	lf, help, err := parseLaunchArgs(args)
	if help {
		verb.PaintUsage(streams.Out, func(w io.Writer) { printLaunchUsage(w, s) })
		return verb.ExitOK
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n", s.verb, err)
		verb.PaintUsage(streams.Err, func(w io.Writer) { printLaunchUsage(w, s) })
		return verb.ExitUsage
	}
	if s.provider != "" && lf.provider == "" && (lf.profile != "" || lf.auth != "" || lf.oauth || lf.apiKey || lf.account != "") {
		lf.provider = s.provider
	}
	if err := checkLaunchGUI(s.agent, lf); err != nil {
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n", s.verb, err)
		return verb.ExitUsage
	}
	if err := ownLoginOpencodeFlags(ctx, s.agent, lf); err != nil {
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n", s.verb, err)
		return verb.ExitUsage
	}
	return runLaunchOrDetach(ctx, s.verb, s.agent, lf, args, streams)
}

// RunDatabricksLaunch is the bare `databricks [MODEL] [flags] [-- args]` form: Claude Code on a Databricks profile.
// help paints the databricks verb's usage page, which the caller's spec owns.
func RunDatabricksLaunch(ctx context.Context, args []string, streams verb.IO, help func(io.Writer)) int {
	var model string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		model, args = args[0], args[1:]
	}
	lf, wantHelp, err := parseLaunchArgs(args)
	if wantHelp {
		verb.PaintUsage(streams.Out, help)
		return verb.ExitOK
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code databricks: %v\n", err)
		verb.PaintUsage(streams.Err, help)
		return verb.ExitUsage
	}
	if lf.desktop {
		return runDbxDesktopSession(ctx, string(lf.profile), streams)
	}
	if model != "" {
		lf.model = string(route.ModelID(model).Normalize())
	}
	lf.provider = route.ProviderDatabricks
	if lf.profile == "" {
		profile, err := firstDbxProfile(ctx, lf.vaultPath)
		if err != nil {
			return verb.FailRuntime(streams, "databricks", err)
		}
		lf.profile = profile
	}
	return runLaunch(ctx, "databricks", route.AgentClaude, lf, streams)
}

// nativeClaudeSubcommands manage install, auth or IDE probes without calling a model.
var nativeClaudeSubcommands = []string{
	"auth", "workspace-trust", "update", "upgrade", "install",
	"doctor", "setup-token", "mcp", "plugin", "plugins",
}

// runClaudeLauncher handles bin/claude (`claude --launcher`): VS Code's process wrapper and shell shim.
func runClaudeLauncher(ctx context.Context, args []string, streams verb.IO) int {
	native, args := takeNativeClaude(args)
	if isNativeClaudeSubcommand(args) {
		return execNativeClaude(native, args, streams)
	}
	lf, help, err := parseLaunchArgs(args)
	if help {
		return execNativeClaude(native, args, streams)
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code claude: %v\n", err)
		return verb.ExitUsage
	}
	lf.nativeBin = native
	lf.usePin = true
	return runLaunch(ctx, "claude", route.AgentClaude, lf, streams)
}

// offerMods adds <config dir>/mods to every Claude launch's plugin folders; a caller's own value is kept.
// A print run gets it too: the hooks module itself starts no mod in a session that is not interactive.
func offerMods() {
	if os.Getenv(paths.PluginDirsEnv) != "" {
		return
	}
	dir := filepath.Join(paths.ConfigDir(), "mods")
	if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "plugin.json")); err != nil {
		return
	}
	if err := os.Setenv(paths.PluginDirsEnv, dir); err != nil {
		slog.Warn("mods not offered to the session", "error", err)
	}
}

// takeNativeClaude peels a leading absolute path to a native claude executable passed by VS Code's wrapper.
func takeNativeClaude(args []string) (string, []string) {
	if len(args) == 0 || !filepath.IsAbs(args[0]) {
		return "", args
	}
	if strings.TrimSuffix(filepath.Base(args[0]), ".exe") != "claude" {
		return "", args
	}
	shimDir := filepath.Clean(filepath.Join(paths.ConfigDir(), "bin"))
	if filepath.Clean(filepath.Dir(args[0])) == shimDir {
		return "", args
	}
	if real, err := filepath.EvalSymlinks(args[0]); err == nil && filepath.Clean(filepath.Dir(real)) == shimDir {
		return "", args
	}
	fi, err := os.Stat(args[0])
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return "", args
	}
	return args[0], args[1:]
}

// isNativeClaudeSubcommand reports whether args invoke a non-model claude subcommand or version/help probe.
func isNativeClaudeSubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "--version", "-v", "--help", "-h":
		return true
	}
	for i := 0; i < len(args); i++ {
		name, _, hasVal := strings.Cut(args[i], "=")
		switch name {
		case "--setting-sources", "--debug-file":
			if !hasVal {
				i++
			}
		case "--debug", "-d", "--verbose":
			continue
		default:
			return slices.Contains(nativeClaudeSubcommands, args[i])
		}
	}
	return false
}

func execNativeClaude(native string, args []string, streams verb.IO) int {
	if native == "" {
		var err error
		if native, err = lookVendor("claude"); err != nil {
			return verb.FailRuntime(streams, "claude", fmt.Errorf("vendor CLI %q not found on PATH", "claude"))
		}
	}
	argv := append([]string{native}, args...)
	return verb.FailRuntime(streams, "claude", syscall.Exec(native, argv, os.Environ()))
}

func hasAgentPin(ctx context.Context, agent route.AgentID, vaultPath string) bool {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return false
	}
	pin, ok := snap.records.Agents[agent]
	return ok && (pin.Provider != "" || pin.Profile != "")
}

// HasDatabricksPin reports whether agent is explicitly pinned to Databricks in the vault's agent-records overlay.
func HasDatabricksPin(ctx context.Context, agent route.AgentID) bool {
	return hasDatabricksPin(ctx, agent, "")
}

func hasDatabricksPin(ctx context.Context, agent route.AgentID, vaultPath string) bool {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return false
	}
	pin, ok := snap.records.Agents[agent]
	return ok && pin.Provider == route.ProviderDatabricks
}

// launchFlags are the launcher's own flags; rest goes to the vendor CLI untouched.
type launchFlags struct {
	provider  route.ProviderID
	profile   route.ProfileID
	account   string
	auth      string
	oauth     bool
	apiKey    bool
	model     string
	effort    route.Effort
	scanGate  event.ScanGateMode
	vaultPath string
	direct    bool
	proxy     bool // --proxy: send an own-login launch (or a resume) through the proxy
	// directDefault marks direct as the own-sign-in default, not the caller's flag; it never applies off Anthropic
	directDefault bool
	dryRun        bool
	desktop       bool
	ide           bool
	vscode        bool
	foreground    bool // --foreground: keep an --ide/--desktop launch attached instead of detaching
	aiGateway     bool
	databricks    bool
	nativeBin     string
	usePin        bool
	ownLogin      bool // no selector: the agent's own provider; the model and effort defaults stay the CLI's
	// modelProvider is the provider a prefixed --model names; an explicit selector that disagrees wins, with a note
	modelProvider route.ProviderID
	window        bool            // --model carried the [1m] marker; the CLI is handed it back on the served id
	alias         models.CLIAlias // the CLI's own alias the caller asked by; zero for a model id or catalog alias
	resumed       route.Resolved  // the session's stored route when it drives this launch; the new route must match
	resumedCells  []reach.CellID  // the cells the resumed session's credential admitted
	modelDefault  bool            // no --model given: a held default or resumed model may step down a tier (D2)
	heldMoved     bool            // chainLaunchPlan moved a held launch and noted it; no other move note follows
	rest          []string
}

// parseLaunchArgs reads launcher flags up to "--" or the first argument it does not own, which starts the passthrough.
func parseLaunchArgs(args []string) (lf launchFlags, help bool, err error) {
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		switch name {
		case "--":
			lf.rest = args[i+1:]
			return lf, false, lf.validate()
		case "-h", "--help":
			return lf, true, nil
		case "--dry-run", "--direct", "--proxy", "--desktop", "--ide", "--vscode", "--foreground", "--ai-gateway", "--databricks", "--oauth", "--apikey":
			on, err := launchBool(name, value, hasValue)
			if err != nil {
				return lf, false, err
			}
			lf.setBool(name, on)
		case "--provider", "--profile", "-p", "--account", "--auth", "--model", "--effort", "--scan-gate", "--vault":
			if !hasValue {
				if i+1 >= len(args) {
					return lf, false, fmt.Errorf("%s needs a value", name)
				}
				i++
				value = args[i]
			}
			lf.set(name, value)
		default:
			lf.rest = args[i:]
			return lf, false, lf.validate()
		}
	}
	return lf, false, lf.validate()
}

func (lf *launchFlags) setBool(name string, on bool) {
	switch name {
	case "--direct":
		lf.direct = on
	case "--proxy":
		lf.proxy = on
	case "--desktop":
		lf.desktop = on
	case "--ide":
		lf.ide = on
	case "--vscode":
		lf.vscode = on
	case "--foreground":
		lf.foreground = on
	case "--ai-gateway":
		lf.aiGateway = on
	case "--databricks":
		lf.databricks = on
	case "--oauth":
		lf.oauth = on
	case "--apikey":
		lf.apiKey = on
	default:
		lf.dryRun = on
	}
}

func (lf *launchFlags) validate() error {
	if lf.direct && lf.proxy {
		return errors.New("--direct and --proxy exclude each other")
	}
	if err := lf.validateGUIAndProvider(); err != nil {
		return err
	}
	lf.window = longContext(lf.model)
	lf.model = string(route.ModelID(lf.model).Normalize())
	lf.account = route.Account(lf.account).Normalize()
	rf := ResolveFlags{Auth: lf.auth, OAuth: lf.oauth, APIKey: lf.apiKey}
	if err := rf.normalize(); err != nil {
		return err
	}
	lf.auth = rf.Auth
	if lf.effort != "" && !lf.effort.Valid() {
		return fmt.Errorf("invalid --effort %q (want minimal|low|medium|high|xhigh)", lf.effort)
	}
	if lf.scanGate != "" {
		mode, ok := lf.scanGate.Normalize()
		if !ok {
			return fmt.Errorf("invalid --scan-gate %q (want auto|on|strict|off)", lf.scanGate)
		}
		lf.scanGate = mode
	}
	return nil
}

// launchBool reads a bare boolean flag as true and --flag=<bool> as written.
func launchBool(name, value string, hasValue bool) (bool, error) {
	if !hasValue {
		return true, nil
	}
	on, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s=%q: want true or false", name, value)
	}
	return on, nil
}

func (lf *launchFlags) set(name, value string) {
	switch name {
	case "--provider":
		lf.provider = route.ProviderID(value)
	case "--profile", "-p":
		lf.profile = route.ProfileID(value)
	case "--account":
		lf.account = value
	case "--auth":
		lf.auth = value
	case "--model":
		lf.model = value
	case "--effort":
		lf.effort = route.Effort(strings.ToLower(strings.TrimSpace(value)))
	case "--scan-gate":
		lf.scanGate = event.ScanGateMode(value)
	case "--vault":
		lf.vaultPath = value
	}
}

// directForVault sends a --vault launch direct: the proxy daemon reads profiles and credentials from the default vault.
func directForVault(lf launchFlags, errOut io.Writer) launchFlags {
	if lf.vaultPath == "" || lf.direct || DefaultVaultPath(lf.vaultPath) == DefaultVaultPath("") {
		return lf
	}
	fmt.Fprintln(errOut, "note: --vault routes direct; the proxy daemon reads only the default vault")
	lf.direct = true
	return lf
}

// runLaunch resolves the target, builds the plan and either prints it (--dry-run) or execs the vendor CLI.
func runLaunch(ctx context.Context, name string, agent route.AgentID, lf launchFlags, streams verb.IO) int {
	if agent == route.AgentClaude {
		lf = hoistResumeOverrides(lf)
	}
	target := newLaunchTarget(ctx, agent, lf)
	lf = directForVault(lf, streams.Err)
	if err := populateLaunchRoute(ctx, agent, lf, &target); err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	var lookErr error
	target.Bin, lookErr = launchBinPath(agent, lf)
	if lf.dryRun {
		if err := claudeLaunchSetup(ctx, &target, lf.vaultPath, true); err != nil {
			return verb.FailRuntime(streams, name, err)
		}
		return printLaunchDryRun(ctx, streams, target, lookErr, lf.vaultPath)
	}
	if lookErr != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("vendor binary %q not found", target.Bin))
	}
	if !target.Route.ViaProxy {
		warmProxyBackground()
	}
	if target.Route.Provider.IsDatabricksWorkspace() && lf.profile == "" && lf.resumed.Login == "" {
		HoldLoginSlot(target.Route.Login)() // advance workspace LRU rotation across consecutive launches
	}
	access, err := launchAccessFor(ctx, target.Route, lf.vaultPath, "", 0, cellProfiles(target.Cells),
		sessionFailover(ctx, target.Route, lf))
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	if target.CapEnv, err = capabilityEnv(ctx, agent, route.RunnerCLI, lf.vaultPath); err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	if err := claudeLaunchSetup(ctx, &target, lf.vaultPath, false); err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	plan, err := launch.Build(target, access, os.Environ())
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	return execLaunchPlan(ctx, name, target, plan, streams)
}

// newLaunchTarget is the launch's target before routing: the flags' own fields with the overlays applied.
func newLaunchTarget(ctx context.Context, agent route.AgentID, lf launchFlags) launch.Target {
	target := launch.Target{
		Agent: agent, Model: lf.model, Effort: lf.effort, ScanGate: lf.scanGate, Args: lf.rest,
		GUI: lf.guiKind(), HarnessEnv: loadHarnessEnv(ctx, lf.vaultPath),
	}
	applyLaunchOverlays(&target, lf.rest)
	appendCodexOverlayFlags(&target)
	return target
}

// vendorBinPath is the binary a launch execs: the wrapper's native path, else the one on PATH; on a miss the bare
// name stands in, so a dry run still prints the plan.
func vendorBinPath(agent route.AgentID, native string) (string, error) {
	if native != "" {
		return native, nil
	}
	bin := launch.VendorBin(agent)
	path, err := lookVendor(bin)
	if err != nil {
		return bin, err
	}
	return path, nil
}

// claudeLaunchSetup prepares every Claude launch: offers mods, syncs the user file, limits the picker, freezes
// settings and records the session's route. A dry run writes nothing.
func claudeLaunchSetup(ctx context.Context, t *launch.Target, vaultPath string, dryRun bool) error {
	if t.Agent != route.AgentClaude {
		return nil
	}
	if !dryRun {
		offerMods()
		if err := syncUserSettings(paths.ConfigDir()); err != nil {
			fmt.Fprintf(os.Stderr, "claude-code claude: settings.json not synced: %v\n", err)
		}
	}
	available, err := availableModels(ctx, t)
	if err != nil {
		return err
	}
	disableRemote := !claudeUsesClaudeAILogin(ctx, t.Route, vaultPath)
	if t.SettingsSnapshot, t.Args, err = settingsSnapshot(t.Args, available, disableRemote, dryRun); err != nil || dryRun {
		return err
	}
	var id string
	if id, t.Args = launchSessionID(t.Args); id != "" && t.Routed() {
		if err := recordSessionRoute(id, t.Route, t.Cells); err != nil { // an unrecorded session could not resume on its own route
			return fmt.Errorf("session route not recorded: %w", err)
		}
	}
	return nil
}

// launchSelects reports whether the launch runs on a resolved route: a selector flag or the agent's pin. With neither,
// Claude's own login becomes the Anthropic sign-in route, direct on the CLI's own sign-in unless --proxy is passed;
// other agents keep their own login.
func launchSelects(ctx context.Context, agent route.AgentID, lf launchFlags) (launchFlags, bool, error) {
	resumed := false
	lf.modelDefault = lf.model == ""
	if agent == route.AgentClaude {
		var err error
		if lf, resumed, err = resumeRoute(ctx, lf); err != nil {
			return lf, false, err
		}
		if rec := lf.resumed; rec.Provider != "" {
			lf.ownLogin = rec.Provider == nativeProviderFor(agent) // own-login defaults, such as the model's effort
			return lf, true, nil                                   // a recorded session returns to its provider and profile
		}
		// Every provider's interactive Claude launch defaults to Opus; the pin's model is for dispatched leaves.
		lf.model = cmp.Or(lf.model, launch.DefaultClaudeModel)
	}
	lf.modelProvider = prefixProvider(ctx, lf.vaultPath, lf.model)
	if resumed && lf.modelProvider != "" && lf.modelProvider != nativeProviderFor(agent) && !selects(lf) {
		lf = confirmResumeRoute(ctx, lf, nativeProviderFor(agent), os.Stdin, os.Stderr, stdinTTY())
	}
	if lf.provider == "" && lf.profile == "" && lf.modelProvider != "" {
		lf.provider = lf.modelProvider // a prefixed --model (system.ai.* or databricks-*) selects its provider unless overridden
	}
	if agent == route.AgentGemini {
		lf, ok := selectGeminiLaunch(ctx, lf)
		return lf, ok, nil
	}
	if selects(lf) {
		return lf, true, nil
	}
	if (lf.usePin && hasAgentPin(ctx, agent, lf.vaultPath)) || hasDatabricksPin(ctx, agent, lf.vaultPath) {
		return lf, true, nil
	}
	if agent != route.AgentClaude {
		return lf, false, nil
	}
	lf.provider, lf.ownLogin = nativeProviderFor(agent), true
	lf.directDefault = !lf.direct && !lf.proxy
	lf.direct = !lf.proxy
	return lf, true, nil
}

// finishLaunchRoute checks the resolved route up front and applies the launch's own defaults: a route missing an
// identity field is refused, as is a resume that would leave its session's login or endpoint; a prefixed --model that
// names another provider gets a note, and an own-login launch keeps the model's default effort unless the caller asks.
func finishLaunchRoute(r route.Resolved, lf launchFlags) (route.Resolved, error) {
	if err := r.Validate(); err != nil {
		return route.Resolved{}, err
	}
	r.Served, r.CLIModel = route.ModelID(r.DisplayModel()), cliModelArg(r, lf)
	if rec := lf.resumed; rec.Provider != "" && (r.Login != rec.Login || r.Endpoint != rec.Endpoint) {
		fmt.Fprintf(os.Stderr, "note: this session ran on %s; resuming on %s (D9)\n", rec.Login, r.Login)
	}
	if lf.modelProvider != "" && lf.modelProvider != r.Provider {
		fmt.Fprintf(os.Stderr, "note: %s names %s; running %s on %s·%s\n", lf.model, lf.modelProvider, r.DisplayModel(), r.Provider, r.Profile)
	}
	if lf.ownLogin && !lf.heldMoved && r.Provider != nativeProviderFor(r.Agent) {
		if lf.model == "" {
			fmt.Fprintf(os.Stderr, "note: %s unavailable; running %s on %s·%s\n", nativeProviderFor(r.Agent), r.DisplayModel(), r.Provider, r.Profile)
		} else {
			fmt.Fprintf(os.Stderr, "note: %s is not served on %s; running it on %s·%s\n", lf.model, nativeProviderFor(r.Agent), r.Provider, r.Profile)
		}
	}
	return r, nil
}

// servedElsewhere names the logins that do serve a model the requested scope does not, so the refusal says where to go.
func servedElsewhere(ctx context.Context, agent route.AgentID, rf ResolveFlags, planErr error) string {
	if !errors.Is(planErr, models.ErrUnserved) {
		return ""
	}
	rf.widen = true // diagnostic only: where the model is served
	wider, err := PlanOrWiden(ctx, agent, rf)
	if err != nil {
		return ""
	}
	var logins []string
	for _, h := range wider.Hops {
		if l := string(h.Route.Login); !slices.Contains(logins, l) {
			logins = append(logins, l)
		}
	}
	if len(logins) == 0 {
		return ""
	}
	return "; served on " + strings.Join(logins, ", ")
}

// resumeRoute fills a resumed Claude launch from the session's stored route (provider, profile, direct, kept in
// lf.resumed) and its model; a caller's own selector or --model wins, before or after the resume flag. A stored route
// that is incomplete is an error unless the caller names the route again.
func resumeRoute(ctx context.Context, lf launchFlags) (launchFlags, bool, error) {
	id, model := resumeSession(lf.rest)
	if id == "" {
		return lf, false, nil
	}
	rec, found, err := loadSessionRoute(id)
	if lf.model == "" && found && err == nil { // an overriding selector still keeps the session's model
		lf.model, lf.window = sessionModel(ctx, lf.vaultPath, rec.Route, model), longContext(rec.Route.CLIModel)
	}
	lf.model = cmp.Or(lf.model, model)
	if !found || selects(lf) {
		return lf, lf.model != "", nil
	}
	if err != nil {
		return lf, false, fmt.Errorf("%w; resume it with --provider and --profile (and --model) to store its route again", err)
	}
	r := rec.Route
	lf.provider, lf.profile, lf.direct, lf.resumed = r.Provider, r.Profile, (lf.direct || r.Direct) && !lf.proxy, r
	lf.resumedCells = rec.Cells
	return lf, true, nil
}

// selects reports a caller's own route selector; a resume prompt never overrides one.
func selects(lf launchFlags) bool {
	return lf.provider != "" || lf.profile != "" || lf.auth != "" || lf.account != ""
}

// launchResolveFlags maps the launcher's flags onto the resolver's; a direct launch runs the CLI runner.
func launchResolveFlags(agent route.AgentID, lf launchFlags) ResolveFlags {
	rf := ResolveFlags{
		Provider: string(lf.provider), Profile: string(lf.profile), Account: lf.account, Auth: lf.auth,
		OAuth: lf.oauth, APIKey: lf.apiKey, Model: lf.model, Effort: string(lf.effort),
		VaultPath: lf.vaultPath, Direct: lf.direct,
	}
	if agent != route.AgentOpencode {
		rf.Runner = string(route.RunnerCLI)
	}
	return rf
}

// resolveLaunchRoute names the profile's provider, then takes the primary hop of the same plan `gateway resolve` shows.
func resolveLaunchRoute(ctx context.Context, agent route.AgentID, lf launchFlags) (route.Resolved, error) {
	// Only a pin-driven launch may leave the pin; a caller's own --provider or --profile keeps the strict plan.
	// An own-login default may leave too: a model Anthropic does not serve resolves where it is served, with a note.
	pinDriven := (lf.usePin && lf.provider == "" && lf.profile == "" || lf.ownLogin) && lf.model != ""
	lf, err := applyCLIAlias(ctx, agent, lf)
	if err != nil {
		return route.Resolved{}, err
	}
	if lf.profile != "" {
		reg, err := launchRegistry(ctx, lf.vaultPath)
		if err != nil {
			return route.Resolved{}, err
		}
		if lf.provider, err = launch.FindProfile(reg, lf.provider, lf.profile); err != nil {
			return route.Resolved{}, err
		}
	}
	rf := launchResolveFlags(agent, lf)
	in, err := LoadPickInput(ctx, string(agent), rf)
	if err != nil {
		return route.Resolved{}, err
	}
	plan, planErr := pick.Plan(in)
	if next, ok := stepDownLaunch(ctx, agent, lf, plan); ok {
		return resolveLaunchRoute(ctx, agent, next)
	}
	plan, planErr, widened := maybeWidenLaunchPlan(ctx, agent, &lf, rf, pinDriven, plan, planErr)
	if !widened && len(plan.Hops) > 0 {
		if reg, rerr := launchRegistry(ctx, lf.vaultPath); rerr == nil {
			StampRoutePlan(reg, &plan)
		}
	}
	hop, ok := plan.Primary()
	if planErr != nil || !ok {
		return route.Resolved{}, fmt.Errorf("no route for %s%s: %s%s",
			agent, lf.provider.On(lf.profile), cmp.Or(launchHold(plan), plan.Reason, errText(planErr), "no hop"), servedElsewhere(ctx, agent, rf, planErr))
	}
	if !lf.heldMoved {
		noteHeldMove(plan, hop.Route)
	}
	if widened && agent != route.AgentGemini && hop.Route.Provider == nativeProviderFor(agent) {
		// The agent's own provider serves it: run on the CLI's own login, as the native binary does, not on a vault key.
		return route.Resolved{}, nil
	}
	return settleLaunchRoute(ctx, agent, lf, hop.Route)
}

func maybeWidenLaunchPlan(
	ctx context.Context, agent route.AgentID, lf *launchFlags, rf ResolveFlags, pinDriven bool,
	plan route.RoutePlan, planErr error,
) (route.RoutePlan, error, bool) {
	if held := launchHold(plan); pinDriven && held != "" {
		if next, ok := chainLaunchPlan(ctx, agent, rf, plan, held, lf.heldMoved); ok {
			lf.heldMoved = true
			return next, nil, false // a chained login runs as itself, never the CLI's own sign-in
		}
	}
	if pinDriven && errors.Is(planErr, models.ErrUnserved) {
		rf.widen = true // an own-login launch names its native provider itself
		if wider, werr := PlanOrWiden(ctx, agent, rf); werr == nil {
			return wider, nil, true
		}
	}
	if agent == route.AgentGemini && (planErr != nil || len(plan.Hops) == 0) {
		if wider, ok := widenGeminiLaunchOnGoogle(ctx, *lf, rf); ok {
			return wider, nil, true
		}
		if wider, ok := widenGeminiLaunchToAIGateway(ctx, *lf, rf); ok {
			return wider, nil, true
		}
	}
	return plan, planErr, false
}

// settleLaunchRoute turns the planned hop into the route a launch runs on: its concrete endpoint, the launch's own
// checks and defaults, every further model an alias runs, and last the strict check that no field is missing.
func settleLaunchRoute(ctx context.Context, agent route.AgentID, lf launchFlags, r route.Resolved) (route.Resolved, error) {
	if lf.directDefault && r.Provider != nativeProviderFor(agent) {
		// The direct default is for the owner's own sign-in only: a model served elsewhere goes through the proxy,
		// so the CLI is never handed another provider's credential.
		lf.direct, lf.directDefault = false, false
		return resolveLaunchRoute(ctx, agent, lf)
	}
	reg, err := launchRegistry(ctx, lf.vaultPath)
	if err != nil {
		return route.Resolved{}, err
	}
	prov, prof, ok := reg.Profile(r.Provider, r.Profile)
	if !ok {
		return route.Resolved{}, fmt.Errorf("no registry profile for %s", r.Login)
	}
	if r.Endpoint, err = registry.Endpoint(r, prov, prof); err != nil {
		return route.Resolved{}, err
	}
	if r, err = finishLaunchRoute(r, lf); err != nil {
		return route.Resolved{}, err
	}
	r.Effort = defaultLaunchEffort(ctx, lf, r.Model)
	if err := alsoServed(ctx, agent, lf, r); err != nil {
		return route.Resolved{}, err
	}
	return r, r.Complete()
}

// launchHold names the hold that alone refuses a launch: a session started on a held login gets only refusals
// from the proxy until the hold ends, so the launch stops and says which login waits and until when.
func launchHold(plan route.RoutePlan) string {
	i := slices.IndexFunc(plan.Skipped, func(s route.SkipReason) bool { return s.Gate == "quota" })
	if len(plan.Hops) > 0 || i < 0 {
		return ""
	}
	return fmt.Sprintf("%s has an %s", plan.Skipped[i].Route.Login(), plan.Skipped[i].Reason)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// findProfileProvider resolves the provider owning profile from the default vault's registry.
func findProfileProvider(ctx context.Context, profile route.ProfileID) (route.ProviderID, bool) {
	reg, err := launchRegistry(ctx, "")
	if err != nil {
		return "", false
	}
	return findProfileProviderIn(reg, profile)
}

func findProfileProviderIn(reg *registry.Registry, profile route.ProfileID) (route.ProviderID, bool) {
	prov, err := launch.FindProfile(reg, "", profile)
	return prov, err == nil
}

// launchRegistry reads the provider table; only a missing vault falls back to shipped defaults.
func launchRegistry(ctx context.Context, vaultPath string) (*registry.Registry, error) {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return nil, err
	}
	return snap.reg, nil
}

func firstDbxProfile(ctx context.Context, vaultPath string) (route.ProfileID, error) {
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return "", err
	}
	profiles := reg.DatabricksProfiles()
	for _, p := range profiles {
		if !p.ManualOnly() && p.Surface != route.SurfaceGateway {
			return p.ID, nil
		}
	}
	if len(profiles) == 0 {
		// Routing reads registry profiles only; a ~/.databrickscfg section becomes one through import.
		return "", errors.New("no Databricks profile in the provider registry; add yours with " +
			"`claude-code databricks import ~/.databrickscfg --apply`")
	}
	return profiles[0].ID, nil
}

// launchAccess mints a proxy session token or acquires a direct credential; an own-login launch needs neither.
func launchAccess(ctx context.Context, r route.Resolved, vaultPath, dispatch string, try int) (launch.Access, error) {
	return launchAccessFor(ctx, r, vaultPath, dispatch, try, nil, "")
}

func launchAccessFor(
	ctx context.Context, r route.Resolved, vaultPath, dispatch string, try int, profiles []route.ProfileID,
	failover route.ProfileID,
) (launch.Access, error) {
	if r.Provider == "" {
		return launch.Access{}, nil
	}
	var proxyAddr string
	if r.ViaProxy {
		// The daemon opens the vault as it starts; start it before this process holds the vault's file lock.
		addr, err := ensureProxy(ctx)
		if err != nil {
			return launch.Access{}, fmt.Errorf("proxy: %w", err)
		}
		proxyAddr = addr
	}
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return launch.Access{}, err
	}
	if r.Agent == route.AgentClaude && !r.ViaProxy && claudeUsesClaudeAILogin(ctx, r, vaultPath) {
		prov, prof, _ := reg.Profile(r.Provider, r.Profile)
		base, err := registry.Endpoint(r, prov, prof)
		if err != nil {
			return launch.Access{}, fmt.Errorf("launch: %w", err)
		}
		return launch.Access{BaseURL: base, SignIn: true}, nil
	}
	src := launch.Sources{
		Registry: reg, Acquirer: auth.NewAcquirer(nil, nil).Opening(vaultOpener(vaultPath)),
		Dispatch: dispatch, Try: try, Failover: failover,
	}
	if r.ViaProxy && r.Provider.IsDatabricksWorkspace() {
		src.Profiles = profiles // exactly the session's admitted cells; empty keeps the route's own profile
	}
	if r.ViaProxy {
		if src.Minter, err = openProxyMinter(ctx, vaultPath); err != nil {
			return launch.Access{}, err
		}
		src.ProxyRoot = proxyAddr
	}
	return launch.Resolve(ctx, r, src)
}

// openProxyMinter reads the router secret under a read-only open when present, falling back to write only to seed it.
func openProxyMinter(ctx context.Context, vaultPath string) (launch.Minter, error) {
	if store, err := OpenVaultReadOnly(ctx, vaultPath); err == nil {
		minter, merr := proxyMinter(ctx, store)
		_ = store.Close()
		if merr == nil {
			return minter, nil
		}
	}
	store, err := OpenVaultStore(ctx, vaultPath)
	if err != nil {
		return nil, fmt.Errorf("open vault: %w", err)
	}
	defer func() { _ = store.Close() }()
	return proxyMinter(ctx, store)
}

// proxyMinter signs with the same router secret the daemon verifies with.
func proxyMinter(ctx context.Context, store *vault.Store) (launch.Minter, error) {
	secret, err := auth.LoadRouterSecret(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("router secret: %w", err)
	}
	return auth.NewSessionSigner(secret)
}

func ensureProxy(ctx context.Context) (string, error) {
	life := proxyController{}.lifecycle()
	st, err := life.Status(ctx)
	if err != nil {
		return "", err
	}
	if !st.Healthy {
		if err := startProxyDaemon(ctx); err != nil {
			return "", err
		}
		if st, err = life.Status(ctx); err != nil {
			return "", err
		}
	}
	if st.Health == nil || st.Health.Addr == "" {
		return "", errors.New("daemon answered /healthz without an address")
	}
	return st.Health.Addr, nil
}

// printLaunchDryRun shows the label, argv and env names; it mints nothing and starts nothing.
func printLaunchDryRun(ctx context.Context, streams verb.IO, t launch.Target, lookErr error, vaultPath string) int {
	path, access := dryRunPath(ctx, t, vaultPath)
	plan, err := launch.Build(t, access, os.Environ())
	if err != nil {
		return verb.FailRuntime(streams, "launch", err)
	}
	w := streams.Out
	fmt.Fprintln(w, plan.Label)
	fmt.Fprintf(w, "path: %s\n", path)
	bin := plan.Bin
	if lookErr != nil {
		bin += " (not found on PATH)"
	}
	fmt.Fprintf(w, "bin: %s\n", bin)
	fmt.Fprintf(w, "argv: %s\n", strings.Join(plan.Argv, " "))
	fmt.Fprintf(w, "env set: %s\n", namesOrDash(plan.Set))
	fmt.Fprintf(w, "env unset: %s\n", namesOrDash(plan.Unset))
	return verb.ExitOK
}

// dryRunPath describes how the child reaches its model and the access it would get, without minting or starting.
func dryRunPath(ctx context.Context, t launch.Target, vaultPath string) (string, launch.Access) {
	r := t.Route
	switch {
	case r.Provider == "":
		return "own login (no route env)", launch.Access{}
	case !r.ViaProxy:
		var a launch.Access
		if reg, err := launchRegistry(ctx, vaultPath); err == nil {
			if prov, prof, ok := reg.Profile(r.Provider, r.Profile); ok {
				a.BaseURL, _ = registry.Endpoint(r, prov, prof) // an unusable base shows as empty; launch reports the error
				a.SignIn = prov.EffectiveAuth(prof).Kind == string(reach.AuthCLI)
			}
		}
		if a.SignIn {
			if r.Provider == route.ProviderAnthropic {
				if claudeUsesClaudeAILogin(ctx, r, vaultPath) {
					return "the CLI's own claude.ai sign-in (CLAUDE_CODE_OAUTH_TOKEN unset)", a
				}
				return "the CLI's own sign-in (CLAUDE_CODE_OAUTH_TOKEN is set at launch when the vault holds it)", a
			}
			return "the CLI's own sign-in", a
		}
		return fmt.Sprintf("direct %s (%s; credential acquired at launch)", a.BaseURL, r.Exposure), a
	}
	addr, state := DefaultProxyAddr, "not running; started at launch"
	st, err := proxyController{}.lifecycle().Status(ctx)
	if err == nil && st.Healthy && st.Health != nil {
		addr, state = st.Health.Addr, "running; token minted at launch"
	}
	if len(t.Cells) > 1 {
		root := "http://" + strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(addr, "http://"), "https://"), "/")
		return fmt.Sprintf("proxy %s (%d profiles; %s)", root, len(t.Cells), state), launch.Access{BaseURL: root}
	}
	base := launch.ProxyBase(addr, r.Profile)
	return fmt.Sprintf("proxy %s (%s)", base, state), launch.Access{BaseURL: base}
}

func namesOrDash(names []string) string {
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, " ")
}

func printLaunchUsage(w io.Writer, s launchSpec) {
	usage := []string{"[flags] [--] [args...]"}
	if s.verb == "anthropic" {
		usage = append(usage, "science [--port N] [--dry-run] [claude-science args...]")
	}
	verb.WriteHelpPage(w, s.verb, usage, verb.FlagItems(LaunchFlagRows(false)), []string{
		"With no --profile or --provider the vendor CLI runs on its own login. With one,",
		"the route comes from the same plan as `gateway resolve`, through the loopback",
		"proxy or direct as the route says. The first argument the launcher does not own,",
		"or everything after --, goes to the vendor CLI.",
	})
}

// LaunchFlagRows lists the launcher's own flags; they are parsed by hand, so no flag.FlagSet can list them.
func LaunchFlagRows(desktop bool) []verb.HelpRow {
	rows := []verb.HelpRow{
		{Name: "--account", Summary: "select a profile by account handle (e.g. @edotau)"},
		{Name: "--ai-gateway", Summary: "shorthand for --provider ai-gateway"},
		{Name: "--apikey", Summary: "select an API-key/PAT profile (key|pat)"},
		{Name: "--auth", Summary: "select a profile by auth mode (oauth|apikey|cli|key|pat|m2m|none)"},
		{Name: "--databricks", Summary: "shorthand for --provider databricks"},
		{Name: "--direct", Summary: "skip the proxy and hand the vendor CLI the provider credential"},
		{Name: "--dry-run", Summary: "print the label, argv and env var names it would set; never values"},
		{Name: "--effort", Summary: "reasoning effort (minimal|low|medium|high|xhigh)"},
		{Name: "--foreground", Summary: "gemini/agy --ide/--desktop: keep the terminal attached until the window ends"},
		{Name: "--ide", Summary: "gemini/agy: one-time Antigravity IDE launch; closing reverts to default sign-in"},
		{Name: "--vscode", Summary: "gemini/agy: one-time VS Code window with Antigravity extension (works in WSL/SSH)"},
		{Name: "--model", Summary: "plain model id or alias"},
		{Name: "--oauth", Summary: "select a user/subscription OAuth profile (cli|oauth)"},
		{Name: "--proxy", Summary: "send an own-login launch or a resumed session through the proxy"},
		{Name: "--profile", Summary: "provider profile to route through (short: -p)"},
		{Name: "--provider", Summary: "provider that owns the profile"},
		{Name: "--scan-gate", Summary: "PreToolUse scan gate mode (auto|on|strict|off)"},
		{Name: "--vault", Summary: "vault database path"},
	}
	if desktop {
		rows = append(rows, verb.HelpRow{Name: "--desktop", Summary: "start Claude Desktop on the profile instead of Claude Code"})
	}
	return rows
}

// PrepareDispatchHop gives a routed hop the access a launch gets: proxy token or credential, env, and its endpoint.
func PrepareDispatchHop(ctx context.Context, spec subagents.LaunchSpec) (subagents.LaunchSpec, error) {
	r := spec.Route
	if r.EndpointSpec == nil || r.Binding == nil {
		if reg, err := launchRegistry(ctx, ""); err == nil {
			r = StampResolved(reg, r)
			spec.Route = r
		}
	}
	access, err := launchAccess(ctx, r, "", string(spec.Trace.Dispatch), spec.Try)
	if err != nil {
		return spec, err
	}
	target := launch.Target{Agent: r.Agent, Route: r, HarnessEnv: loadHarnessEnv(ctx, "")}
	target.Models = launchModelList(ctx, r, []route.ProfileID{r.Profile})
	if err := applyAgentModels(ctx, &target); err != nil {
		return spec, err
	}
	applyDispatchOverlays(&target, spec.Env)
	// A capability's secret is an extra for the child: one that cannot be read is reported and the dispatch still runs.
	if target.CapEnv, err = capabilityEnv(ctx, r.Agent, r.Runner, ""); err != nil {
		slog.Warn("dispatch: capability secrets not delivered", "error", err)
		target.CapEnv = nil
	}
	plan, err := launch.Build(target, access, spec.Env)
	if err != nil {
		return spec, err
	}
	spec.Env = plan.Env
	if access.Token != "" { // pi reads its key from this one name instead of guessing among the inherited *_TOKEN vars
		spec.Env = append(spec.Env, launch.DispatchTokenEnv+"="+access.Token)
	}
	spec.Route.Endpoint = launch.AgentEndpoint(r, access)
	return spec, nil
}

// launchModelList is the verified Databricks/AI Gateway models gemini or opencode may run on the session's profiles;
// the launch model is not repeated here. Another agent or provider lists only its launch model (nil).
func launchModelList(ctx context.Context, r route.Resolved, profiles []route.ProfileID) []string {
	if !r.ViaProxy || (r.Agent != route.AgentGemini && r.Agent != route.AgentOpencode) ||
		(r.Agent == route.AgentGemini && r.Wire != route.WireGemini) {
		return nil
	}
	if r.Provider == route.ProviderGoogle {
		cat, _ := launchCatalog(ctx, "")
		var out []string
		for _, m := range catalogGeminiModels(cat) {
			if m.ID != r.Model {
				out = append(out, string(m.ID))
			}
		}
		return out
	}
	if !r.Provider.IsDatabricksWorkspace() || (r.Provider == route.ProviderDatabricks && isSystemAIModel(r)) {
		return nil
	}
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil
	}
	var ids []route.ModelID
	for _, c := range rows.checks {
		cell := c.Cell
		okRow := cell.Provider == route.ProviderDatabricks && cell.Group == reach.GroupServing && slices.Contains(profiles, cell.Profile)
		if r.Provider == route.ProviderAIGateway {
			okRow = matchesAIGatewayProfile(cell, profiles)
		}
		if !okRow || cell.Model == r.Model || slices.Contains(ids, cell.Model) {
			continue
		}
		if r.Agent == route.AgentGemini && c.Wire != route.WireGemini {
			continue
		}
		ids = append(ids, cell.Model)
	}
	slices.Sort(ids)
	var out []string
	for _, id := range filterModelsForAgent(r.Agent, r.Runner, ids, nil) {
		out = append(out, string(id))
	}
	return out
}

// WithProfileProvider fills the provider a bare --profile belongs to, the same lookup the launchers make.
func WithProfileProvider(ctx context.Context, rf ResolveFlags) ResolveFlags {
	if rf.Profile != "" && rf.Provider == "" {
		if prov, ok := findProfileProvider(ctx, route.ProfileID(rf.Profile)); ok {
			rf.Provider = string(prov)
		}
	}
	return rf
}

// PiBinName is the executable name of the Pi runner (pi is a runner, never an agent).
const PiBinName = "pi"

// VendorBin resolves a vendor binary on PATH because drivers never search; a miss keeps the bare name.
func VendorBin(name string) string {
	if p, err := lookVendor(name); err == nil {
		return p
	}
	return name
}

// longContext reports the client-only [1m] marker on a model name, which route.ModelID.Normalize strips.
func longContext(model string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), "[1m]")
}

// cliModelArg is the model argument the CLI is handed: an alias only it can act on, else the served id, with the
// caller's [1m] marker put back.
func cliModelArg(r route.Resolved, lf launchFlags) string {
	switch {
	case lf.alias.Pass:
		return lf.alias.Name
	case lf.window:
		return r.DisplayModel() + "[1m]"
	}
	return r.DisplayModel()
}

// launchCatalog reads the model catalog; only a missing vault falls back to shipped defaults.
func launchCatalog(ctx context.Context, vaultPath string) (*models.Catalog, error) {
	snap, err := loadOverlaySnapshot(ctx, vaultPath)
	if err != nil {
		return nil, err
	}
	return snap.cat, nil
}

// applyCLIAlias swaps one of the agent's own aliases (default, best, opusplan) for the model its row names and keeps
// the row, so the route is planned in full on the session's provider and profile; any other name passes unchanged.
func applyCLIAlias(ctx context.Context, agent route.AgentID, lf launchFlags) (launchFlags, error) {
	if lf.model == "" {
		return lf, nil
	}
	cat, err := launchCatalog(ctx, lf.vaultPath)
	if err != nil {
		return lf, err
	}
	if row, ok := cat.CLIAlias(agent, lf.model); ok {
		lf.alias, lf.model = row, string(row.Model)
	}
	return lf, nil
}

// alsoServed checks that every further model the alias runs has a route on the same login as r, so the CLI never
// switches to a model the session's route cannot serve; holds are ignored, as this asks what is served.
func alsoServed(ctx context.Context, agent route.AgentID, lf launchFlags, r route.Resolved) error {
	for _, id := range lf.alias.Also {
		rf := launchResolveFlags(agent, lf)
		rf.Provider, rf.Profile, rf.Model = string(r.Provider), string(r.Profile), string(id)
		in, err := LoadPickInput(ctx, string(agent), rf)
		if err != nil {
			return err
		}
		in.Quota = nil
		plan, planErr := pick.Plan(in)
		if hop, ok := plan.Primary(); planErr != nil || !ok || hop.Route.Login != r.Login {
			return fmt.Errorf("%s also runs %s, which has no route on %s: %s",
				lf.alias.Name, id, r.Login, cmp.Or(plan.Reason, errText(planErr), "another login serves it"))
		}
	}
	return nil
}

// sessionModel is the model a resumed session returns to: the CLI alias it was launched by while its transcript still
// runs one of that alias's models, else the model the transcript last ran, else the stored one.
func sessionModel(ctx context.Context, vaultPath string, rec route.Resolved, last string) string {
	if cat, err := launchCatalog(ctx, vaultPath); err == nil {
		if row, ok := cat.CLIAlias(rec.Agent, rec.CLIModel); ok {
			runs := func(id route.ModelID) bool { return strings.HasSuffix(last, string(id)) }
			if last == "" || runs(row.Model) || slices.ContainsFunc(row.Also, runs) {
				return row.Name
			}
		}
	}
	return cmp.Or(last, string(rec.Model))
}
