package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/tui"
	"github.com/edotau/claude-code/internal/verb"
)

// NewDesktopVerb returns the unified "desktop" CLI verb for Claude Code, Antigravity, and Codex GUI sessions.
func NewDesktopVerb() verb.Verb {
	return verb.Verb{
		Name:    "desktop",
		Summary: "open Claude Code, Antigravity or Codex in Desktop, IDE or VS Code",
		Run:     runDesktopCLI,
	}
}

type desktopAsk struct {
	agent       route.AgentID
	ui          string
	pick        bool
	positionals []string
	lf          launchFlags
}

func runDesktopCLI(ctx context.Context, args []string, streams verb.IO) int {
	ask, help, err := parseDesktopArgs(args)
	if help {
		verb.PaintUsage(streams.Out, printDesktopUsage)
		return verb.ExitOK
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code desktop: %v\n", err)
		verb.PaintUsage(streams.Err, printDesktopUsage)
		return verb.ExitUsage
	}
	if err := resolveDesktopTargets(ctx, &ask); err != nil {
		fmt.Fprintf(streams.Err, "claude-code desktop: %v\n", err)
		return verb.ExitUsage
	}
	if code := completeDesktopChoices(ctx, &ask, streams); code != -1 {
		return code
	}
	applyDesktopUIFlag(&ask.lf, ask.ui)
	if err := ask.lf.validate(); err != nil {
		fmt.Fprintf(streams.Err, "claude-code desktop: %v\n", err)
		return verb.ExitUsage
	}
	if err := checkLaunchGUI(ask.agent, ask.lf); err != nil {
		fmt.Fprintf(streams.Err, "claude-code desktop: %v\n", err)
		return verb.ExitUsage
	}
	verbName := verbForDesktopAgent(ask.agent)
	return runLaunchOrDetach(ctx, verbName, ask.agent, ask.lf, buildDesktopDetachArgs(ask.lf), streams)
}

func parseDesktopArgs(args []string) (ask desktopAsk, help bool, err error) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			ask.lf.rest = append(ask.lf.rest, args[i+1:]...)
			return ask, false, nil
		}
		if args[i] == "-h" || args[i] == "--help" {
			return ask, true, nil
		}
		if !strings.HasPrefix(args[i], "-") {
			ask.positionals = append(ask.positionals, args[i])
			continue
		}
		step, derr := parseDesktopFlag(&ask, args, i)
		if derr != nil {
			return ask, false, derr
		}
		i += step
	}
	return ask, false, nil
}

func parseDesktopFlag(ask *desktopAsk, args []string, i int) (int, error) {
	name, value, hasValue := strings.Cut(args[i], "=")
	switch name {
	case "--pick":
		on, err := launchBool(name, value, hasValue)
		ask.pick = on
		return 0, err
	case "--agent", "--ui":
		step, val, err := takeFlagValue(name, value, hasValue, args, i)
		if err != nil {
			return 0, err
		}
		return step, applyDesktopAgentOrUI(ask, name, val)
	case "--desktop", "--ide", "--vscode":
		on, err := launchBool(name, value, hasValue)
		if err != nil || !on {
			return 0, err
		}
		return 0, setDesktopUI(ask, strings.TrimPrefix(name, "--"))
	case "--databricks", "--ai-gateway":
		return 0, parseDesktopProviderBool(&ask.lf, name, value, hasValue)
	case "--dry-run", "--direct", "--proxy", "--foreground", "--oauth", "--apikey":
		on, err := launchBool(name, value, hasValue)
		if err != nil {
			return 0, err
		}
		ask.lf.setBool(name, on)
		return 0, nil
	case "--provider", "--profile", "-p", "--account", "--auth", "--model", "--effort", "--scan-gate", "--vault":
		step, val, err := takeFlagValue(name, value, hasValue, args, i)
		if err != nil {
			return 0, err
		}
		ask.lf.set(name, val)
		return step, nil
	default:
		return 0, fmt.Errorf("unknown flag %q (pass extra editor flags after --)", name)
	}
}

func applyDesktopAgentOrUI(ask *desktopAsk, name, val string) error {
	if name == "--agent" {
		ag, ok := parseDesktopAgent(val)
		if !ok {
			return fmt.Errorf("unknown agent %q (want claudecode|antigravity|codex)", val)
		}
		ask.agent = ag
		return nil
	}
	ui, ok := parseDesktopUI(val)
	if !ok {
		return fmt.Errorf("unknown --ui %q (want desktop|ide|vscode)", val)
	}
	return setDesktopUI(ask, ui)
}

func parseDesktopProviderBool(lf *launchFlags, name, value string, hasValue bool) error {
	if hasValue && value != "" && value != "true" && value != "false" {
		lf.setBool(name, true)
		lf.profile = route.ProfileID(value)
		return nil
	}
	on, err := launchBool(name, value, hasValue)
	if err != nil {
		return err
	}
	lf.setBool(name, on)
	return nil
}

func takeFlagValue(name, value string, hasValue bool, args []string, i int) (int, string, error) {
	if hasValue {
		return 0, value, nil
	}
	if i+1 >= len(args) {
		return 0, "", fmt.Errorf("%s needs a value", name)
	}
	return 1, args[i+1], nil
}

func setDesktopUI(ask *desktopAsk, ui string) error {
	if ask.ui != "" && ask.ui != ui {
		return errors.New("--desktop, --ide and --vscode exclude each other")
	}
	ask.ui = ui
	return nil
}

func parseDesktopAgent(raw string) (route.AgentID, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claudecode", "claude-code", "claude":
		return route.AgentClaude, true
	case "antigravity", "agy", "gemini":
		return route.AgentGemini, true
	case "codex":
		return route.AgentCodex, true
	default:
		return "", false
	}
}

func parseDesktopUI(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "desktop", "ide", "vscode":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}

func resolveDesktopTargets(ctx context.Context, ask *desktopAsk) error {
	for _, tok := range ask.positionals {
		if ask.agent == "" {
			if ag, ok := parseDesktopAgent(tok); ok {
				ask.agent = ag
				continue
			}
		}
		if ask.ui == "" {
			if ui, ok := parseDesktopUI(tok); ok {
				if err := setDesktopUI(ask, ui); err != nil {
					return err
				}
				continue
			}
		}
		if err := applyDesktopRouteToken(ctx, &ask.lf, tok); err != nil {
			return err
		}
	}
	return nil
}

func applyDesktopRouteToken(ctx context.Context, lf *launchFlags, tok string) error {
	low := strings.ToLower(strings.TrimSpace(tok))
	switch low {
	case "default", "native", "own":
		return nil
	case "databricks", "dbx":
		lf.databricks, lf.provider = true, route.ProviderDatabricks
		return nil
	case "ai-gateway":
		lf.aiGateway, lf.provider = true, route.ProviderAIGateway
		return nil
	}
	if reg, err := launchRegistry(ctx, lf.vaultPath); err == nil {
		if _, ok := reg.Provider(route.ProviderID(low)); ok {
			lf.provider = route.ProviderID(low)
			return nil
		}
		if prov, err := launch.FindProfile(reg, lf.provider, route.ProfileID(tok)); err == nil {
			lf.profile, lf.provider = route.ProfileID(tok), prov
			return nil
		}
	}
	if info, err := os.Stat(tok); err == nil && info.IsDir() {
		lf.rest = append(lf.rest, tok)
		return nil
	}
	return fmt.Errorf("unknown target %q (want agent claudecode|antigravity|codex, a configured provider/profile, or a folder)", tok)
}

type byteReader struct{ r io.Reader }

func (b byteReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return b.r.Read(p)
}

func completeDesktopChoices(ctx context.Context, ask *desktopAsk, streams verb.IO) int {
	needAgent, needUI := ask.agent == "", ask.ui == ""
	needRoute := ask.pick || (needAgent && needUI && !selects(ask.lf) && !ask.lf.databricks && !ask.lf.aiGateway)
	if !needAgent && !needUI && !needRoute {
		return -1
	}
	if !ask.pick && !ansi.IsTTY(streams.Out) {
		fmt.Fprintln(streams.Err, "claude-code desktop: specify an agent (claudecode|antigravity|codex) and UI (--desktop|--ide|--vscode), or pass --pick")
		verb.PaintUsage(streams.Err, printDesktopUsage)
		return verb.ExitUsage
	}
	in := io.Reader(byteReader{r: streams.In})
	if needAgent {
		item, err := tui.Choose(in, streams.Out, "Agent", desktopAgentItems())
		if err != nil {
			return verb.FailRuntime(streams, "desktop", err)
		}
		ask.agent, _ = parseDesktopAgent(item.Command)
	}
	if needUI {
		item, err := tui.Choose(in, streams.Out, "UI", desktopUIItems())
		if err != nil {
			return verb.FailRuntime(streams, "desktop", err)
		}
		ask.ui = item.Command
	}
	if needRoute && !selects(ask.lf) && !ask.lf.databricks && !ask.lf.aiGateway {
		if err := chooseDesktopRoute(ctx, ask, in, streams.Out); err != nil {
			return verb.FailRuntime(streams, "desktop", err)
		}
	}
	return -1
}

func desktopAgentItems() []tui.Item {
	return []tui.Item{
		{Group: "AGENT", Command: "claudecode", Summary: "Claude Code (Claude.app, Antigravity IDE, VS Code)"},
		{Group: "AGENT", Command: "antigravity", Summary: "Antigravity (Antigravity.app, Antigravity IDE, VS Code)"},
		{Group: "AGENT", Command: "codex", Summary: "Codex (Codex.app, Antigravity IDE, VS Code)"},
	}
}

func desktopUIItems() []tui.Item {
	return []tui.Item{
		{Group: "UI", Command: "desktop", Summary: "Native desktop app (--desktop)"},
		{Group: "UI", Command: "ide", Summary: "Antigravity IDE window (--ide)"},
		{Group: "UI", Command: "vscode", Summary: "Visual Studio Code window (--vscode)"},
	}
}

type desktopRouteItem struct {
	tui.Item
	provider route.ProviderID
	profile  route.ProfileID
}

func chooseDesktopRoute(ctx context.Context, ask *desktopAsk, in io.Reader, out io.Writer) error {
	routes := desktopRouteItems(ctx, ask.agent, ask.lf.vaultPath)
	items := make([]tui.Item, len(routes))
	for i, item := range routes {
		items[i] = item.Item
	}
	selected, err := tui.Choose(in, out, "Profile or provider", items)
	if err != nil {
		return err
	}
	item := routes[slices.Index(items, selected)]
	ask.lf.provider, ask.lf.profile = item.provider, item.profile
	return nil
}

func desktopRouteItems(ctx context.Context, agent route.AgentID, vaultPath string) []desktopRouteItem {
	items := []desktopRouteItem{
		{Item: tui.Item{Group: "DEFAULT", Command: "default", Summary: "Native own-login sign-in"}},
	}
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return items
	}
	var providers, profiles []desktopRouteItem
	for _, spec := range reg.AllProviders() {
		if spec.Disabled || !spec.ID.Valid() || (agent != "" && !slices.Contains(agentsForProvider(spec.ID), agent)) {
			continue
		}
		providers = append(providers, desktopRouteItem{
			Item: tui.Item{Group: "PROVIDERS", Command: string(spec.ID), Summary: spec.Name}, provider: spec.ID,
		})
		for _, prof := range reg.Accounts(spec.ID) {
			if prof.Disabled {
				continue
			}
			profiles = append(profiles, desktopRouteItem{
				Item: tui.Item{
					Group: "PROFILES", Command: string(prof.ID),
					Summary: fmt.Sprintf("%s·%s (%s)", spec.ID, prof.ID, prof.Billing),
				},
				provider: spec.ID, profile: prof.ID,
			})
		}
	}
	return append(append(items, providers...), profiles...)
}

func applyDesktopUIFlag(lf *launchFlags, ui string) {
	switch ui {
	case "desktop":
		lf.desktop = true
	case "ide":
		lf.ide = true
	case "vscode":
		lf.vscode = true
	}
}

func verbForDesktopAgent(agent route.AgentID) string {
	switch agent {
	case route.AgentGemini:
		return "agy"
	case route.AgentCodex:
		return "codex"
	default:
		return "claude"
	}
}

func buildDesktopDetachArgs(lf launchFlags) []string {
	var out []string
	if gui := lf.guiKind(); gui != "" {
		out = append(out, "--"+gui)
	}
	if lf.databricks {
		out = append(out, "--databricks")
	} else if lf.aiGateway {
		out = append(out, "--ai-gateway")
	} else if lf.provider != "" {
		out = append(out, "--provider", string(lf.provider))
	}
	if lf.profile != "" {
		out = append(out, "--profile", string(lf.profile))
	}
	if lf.account != "" {
		out = append(out, "--account", lf.account)
	}
	if lf.auth != "" {
		out = append(out, "--auth", lf.auth)
	}
	if lf.oauth {
		out = append(out, "--oauth")
	}
	if lf.apiKey {
		out = append(out, "--apikey")
	}
	if lf.model != "" {
		out = append(out, "--model", lf.model)
	}
	if lf.effort != "" {
		out = append(out, "--effort", string(lf.effort))
	}
	if lf.scanGate != "" {
		out = append(out, "--scan-gate", string(lf.scanGate))
	}
	if lf.direct {
		out = append(out, "--direct")
	}
	if lf.proxy {
		out = append(out, "--proxy")
	}
	if lf.vaultPath != "" {
		out = append(out, "--vault", lf.vaultPath)
	}
	if len(lf.rest) > 0 {
		out = append(append(out, "--"), lf.rest...)
	}
	return out
}

func printDesktopUsage(w io.Writer) {
	verb.WriteHelpPage(w, "desktop", []string{
		"[<claudecode|antigravity|codex>] [--desktop|--ide|--vscode] [<profile|provider>] [flags] [-- <folder>]",
	}, verb.FlagItems([]verb.HelpRow{
		{Name: "--agent", Summary: "agent to open: claudecode|antigravity|codex"},
		{Name: "--ai-gateway", Summary: "route through Databricks AI Gateway"},
		{Name: "--databricks", Summary: "route through Databricks serving endpoints"},
		{Name: "--desktop", Summary: "open native Desktop app (Claude.app, Antigravity.app, codex app)"},
		{Name: "--dry-run", Summary: "print resolved route, binary, argv and env names without launching"},
		{Name: "--effort", Summary: "reasoning effort (minimal|low|medium|high|xhigh)"},
		{Name: "--foreground", Summary: "keep the terminal attached until the GUI window closes"},
		{Name: "--ide", Summary: "open one-time Antigravity IDE window for the selected agent"},
		{Name: "--model", Summary: "plain model id or alias"},
		{Name: "--pick", Summary: "interactively choose agent, UI, and profile/provider"},
		{Name: "--profile", Summary: "provider profile to route through (short: -p)"},
		{Name: "--provider", Summary: "provider to route through (databricks|anthropic|google|openai|github)"},
		{Name: "--ui", Summary: "UI surface: desktop|ide|vscode"},
		{Name: "--vscode", Summary: "open one-time Visual Studio Code window for the selected agent"},
	}), []string{
		"Bare on a terminal opens an interactive picker for agent, UI and profile/provider.",
		"Standalone shim `<bin>/desktop` forwards directly to `claude-code desktop`.",
	})
}

func printLaunchUsage(w io.Writer, s launchSpec) {
	usage := []string{"[flags] [--] [args...]"}
	if s.verb == "anthropic" {
		usage = append(usage, "science [--port N] [--dry-run] [claude-science args...]")
	}
	bare := "With no --profile or --provider the vendor CLI runs on the agent's pin, else its own login. With one,"
	if s.provider != "" {
		bare = "With no --profile or --provider the vendor CLI runs on its own login, never a pin. With one,"
	}
	verb.WriteHelpPage(w, s.verb, usage, verb.FlagItems(LaunchFlagRows(s.agent, false)), []string{
		bare,
		"the route comes from the same plan as `gateway resolve`, through the loopback",
		"proxy or direct as the route says. The first argument the launcher does not own,",
		"or everything after --, goes to the vendor CLI.",
	})
}

// LaunchFlagRows lists the launcher's own flags for agent; they are parsed by hand, so no flag.FlagSet can list them.
func LaunchFlagRows(agent route.AgentID, claudeDesktop bool) []verb.HelpRow {
	rows := []verb.HelpRow{
		{Name: "--account", Summary: "select a profile by account handle (e.g. @edotau)"},
		{Name: "--ai-gateway", Summary: "shorthand for --provider ai-gateway"},
		{Name: "--apikey", Summary: "select an API-key/PAT profile (key|pat)"},
		{Name: "--auth", Summary: "select a profile by auth mode (oauth|apikey|cli|key|pat|m2m|none)"},
		{Name: "--databricks", Summary: "shorthand for --provider databricks"},
		{Name: "--direct", Summary: "skip the proxy and hand the vendor CLI the provider credential"},
		{Name: "--dry-run", Summary: "print the label, argv and env var names it would set; never values"},
		{Name: "--effort", Summary: "reasoning effort (minimal|low|medium|high|xhigh)"},
		{Name: "--model", Summary: "plain model id or alias"},
		{Name: "--oauth", Summary: "select a user/subscription OAuth profile (cli|oauth)"},
		{Name: "--proxy", Summary: "send an own-login launch or a resumed session through the proxy"},
		{Name: "--profile", Summary: "provider profile to route through (short: -p)"},
		{Name: "--provider", Summary: "provider that owns the profile"},
		{Name: "--scan-gate", Summary: "PreToolUse scan gate mode (auto|on|strict|off)"},
		{Name: "--vault", Summary: "vault database path"},
	}
	if agent == route.AgentCodex {
		rows = append(rows, codexGUIFlagRows()...)
	} else if claudeDesktop || agent == route.AgentClaude || agent == route.AgentGemini {
		rows = append(rows,
			verb.HelpRow{Name: "--desktop", Summary: "one-time Desktop app launch; closing reverts to default sign-in"},
			verb.HelpRow{Name: "--foreground", Summary: "--desktop/--ide/--vscode: keep the terminal attached until exit"},
			verb.HelpRow{Name: "--ide", Summary: "one-time Antigravity IDE launch; closing reverts to default sign-in"},
			verb.HelpRow{Name: "--vscode", Summary: "one-time VS Code window launch; closing reverts to default sign-in"},
		)
		if agent == route.AgentGemini {
			rows = append(rows, verb.HelpRow{Name: "--ghostty", Summary: "open the CLI session in a dedicated Ghostty window"})
		}
	}
	return rows
}
