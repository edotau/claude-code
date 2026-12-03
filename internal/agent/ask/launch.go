package ask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/tools"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// Launch launches the named agent CLI and returns the exit code.
func Launch(name string, args []string) int {
	opts, rest, err := agent.ParseLaunchArgs(args, false)
	if err != nil {
		return helptext.FailUsage("%v", err)
	}
	plan, err := agent.LaunchPlan(context.Background(), name, opts, rest)
	if err == nil {
		warnVersion(name, plan.Binary, opts, rest)
	}
	return agent.RunPlan(name, plan, opts, err)
}

// ideApp describes a macOS Electron IDE bundle that `gemini vscode` can launch with per-window gateway isolation.
type ideApp struct {
	name, label, bundle, mainRel, cliRel string
}

func (a ideApp) mainBin() string { return filepath.Join(a.bundle, a.mainRel) }
func (a ideApp) cliBin() string  { return filepath.Join(a.bundle, a.cliRel) }

var ideApps = map[string]ideApp{
	"vscode": {
		name: "vscode", label: "VS Code", bundle: "/Applications/Visual Studio Code.app",
		mainRel: filepath.Join("Contents", "MacOS", "Code"),
		cliRel:  filepath.Join("Contents", "Resources", "app", "bin", "code"),
	},
	"antigravity": {
		name: "antigravity", label: "Antigravity IDE", bundle: "/Applications/Antigravity IDE.app",
		mainRel: filepath.Join("Contents", "MacOS", "Electron"),
		cliRel:  filepath.Join("Contents", "Resources", "app", "bin", "antigravity-ide"),
	},
}

const (
	cleanMainWait = 10 * time.Second
	cleanMainPoll = 100 * time.Millisecond
)

// takeIDEApp strips --app <name> before "--"; default is "vscode".
func takeIDEApp(args []string) (ideApp, []string, error) {
	appName := "vscode"
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if v, ok := strings.CutPrefix(a, "--app="); ok {
			appName = v
			continue
		}
		if a == "--app" {
			if i+1 >= len(args) {
				return ideApp{}, nil, errors.New("--app requires a value (vscode|antigravity)")
			}
			i++
			appName = args[i]
			continue
		}
		out = append(out, a)
	}
	app, ok := ideApps[strings.ToLower(strings.TrimSpace(appName))]
	if !ok {
		return ideApp{}, nil, fmt.Errorf("unknown --app %q (want vscode|antigravity)", appName)
	}
	return app, out, nil
}

// VSCode is `<agent> vscode [--app vscode|antigravity] [launch flags] [code args…]`: first party unless routed.
func VSCode(name string, here bool, args []string) int {
	if runtime.GOOS != "darwin" && len(args) >= 2 && args[0] == serverEnvFlag {
		return vsCodeServerEnv(name, args[1], args[2:])
	}
	app, restArgs, err := takeIDEApp(args)
	if err != nil {
		return helptext.FailUsage("%s vscode: %v", name, err)
	}
	opts, codeArgs, err := agent.ParseLaunchArgs(restArgs, false)
	if err != nil {
		return helptext.FailUsage("%v", err)
	}
	if runtime.GOOS != "darwin" {
		if app.name != "vscode" {
			return helptext.FailUsage("%s vscode: --app %s needs macOS; elsewhere only vscode's server runs", name, app.name)
		}
		return vsCodeServer(name, restArgs, opts)
	}
	if !opts.PrintEnv && !here {
		vsCodeOpenNote(name, codeArgs)
	}
	if !typedRoute(opts) { // first party by design: no route, no pin
		return vsCodeFirstParty(app, name, codeArgs, opts.PrintEnv)
	}
	return vsCodeRouted(app, name, here, args, opts, codeArgs)
}

// typedRoute reports a typed --profile or --overlay; without one a vscode window keeps the vendor login.
func typedRoute(opts agent.LaunchOptions) bool { return opts.ProfileFlag || opts.Overlay != "" }

// vsCodeRouted opens a routed IDE window; when not running, boots main clean first so gateway env never leaks.
func vsCodeRouted(app ideApp, name string, here bool, args []string, opts agent.LaunchOptions, codeArgs []string) int {
	plan, err := agent.LaunchPlan(vsCodeFailover(opts), name, opts, nil)
	if err != nil {
		return helptext.Fail("%s vscode: %v", name, err)
	}
	dataDir := userDataDirArg(codeArgs)
	main := ideMain(app, dataDir)
	switch {
	case opts.PrintEnv:
		plan.Binary, plan.Argv = app.cliBin(), append([]string{"--new-window"}, codeArgs...)
	case main == 0 && !here: // detach so bootstrap + window open outlives this terminal
		return vsCodeDetach(name, args)
	case main == 0:
		if main, err = bootstrapCleanIDE(app, dataDir, codeArgs); err != nil {
			return helptext.Fail("%s vscode: %v", name, err)
		}
		if err := vsCodeWindow(app, &plan, main, false, codeArgs); err != nil {
			return helptext.Fail("%s vscode: %v", name, err)
		}
	default: // running main: new window's extension host takes only this CLI's env
		if err := vsCodeWindow(app, &plan, main, false, codeArgs); err != nil {
			return helptext.Fail("%s vscode: %v", name, err)
		}
	}
	return agent.RunPlan(name, plan, opts, nil)
}

// bootstrapCleanIDE starts dataDir's main process without AGY_LLM_GATEWAY_* so the routed CLI joins, not becomes, main.
func bootstrapCleanIDE(app ideApp, dataDir string, codeArgs []string) (int, error) {
	sockDir, err := ideUserDataDir(app, dataDir)
	if err != nil {
		return 0, err
	}
	argv := ideBootstrapArgs(codeArgs, dataDir, sockDir)
	cmd := exec.CommandContext(context.Background(), app.mainBin(), argv...)
	cmd.Env = stripGatewayEnv(os.Environ())
	before := mainSockets(sockDir)
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start clean %s: %w", app.label, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	deadline := time.Now().Add(cleanMainWait)
	for time.Now().Before(deadline) {
		ready := newLiveSocket(sockDir, before)
		select { // checked after the probe so a socket served by a process that already quit never counts
		case err := <-exited:
			return 0, fmt.Errorf("clean %s exited before it was ready: %v", app.label, err)
		default:
		}
		if ready {
			return cmd.Process.Pid, nil
		}
		time.Sleep(cleanMainPoll)
	}
	return 0, fmt.Errorf("%s main process did not become ready within %s", app.label, cleanMainWait)
}

// mainSockets maps each `<version>-main.sock` in dir to its file info.
func mainSockets(dir string) map[string]os.FileInfo {
	socks, _ := filepath.Glob(filepath.Join(dir, "*-main.sock"))
	out := make(map[string]os.FileInfo, len(socks))
	for _, p := range socks {
		if st, err := os.Stat(p); err == nil {
			out[p] = st
		}
	}
	return out
}

// newLiveSocket reports a main socket new or rebound since before that accepts a dial (crash leftovers fail both).
func newLiveSocket(dir string, before map[string]os.FileInfo) bool {
	for p, st := range mainSockets(dir) {
		if old, ok := before[p]; ok && os.SameFile(old, st) && old.ModTime().Equal(st.ModTime()) {
			continue
		}
		conn, err := (&net.Dialer{Timeout: cleanMainPoll}).DialContext(context.Background(), "unix", p)
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

// ideUserDataDir is the instance's user data dir: dataDir made absolute, else Application Support/<product nameShort>.
func ideUserDataDir(app ideApp, dataDir string) (string, error) {
	if dataDir != "" {
		return filepath.Abs(dataDir)
	}
	raw, err := os.ReadFile(filepath.Join(app.bundle, "Contents", "Resources", "app", "product.json"))
	if err != nil {
		return "", fmt.Errorf("read %s product.json: %w", app.label, err)
	}
	var product struct {
		NameShort string `json:"nameShort"`
	}
	if err := json.Unmarshal(raw, &product); err != nil || product.NameShort == "" {
		return "", fmt.Errorf("%s product.json has no nameShort: %v", app.label, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support", product.NameShort), nil
}

// ideStartupValueFlags and ideStartupBoolFlags are startup-scoped Electron/VS Code flags forwarded to clean bootstrap.
var (
	ideStartupValueFlags    = []string{"--extensions-dir", "--locale", "--log", "--sync"}
	ideStartupOptionalFlags = []string{"--enable-proposed-api"}
	ideStartupBoolFlags     = []string{"--disable-extensions", "--disable-gpu", "--verbose"}
)

// ideBootstrapArgs keeps startup-scoped IDE flags (with canonical --user-data-dir) and drops workspace/window args.
func ideBootstrapArgs(codeArgs []string, dataDir, sockDir string) []string {
	var out []string
	if dataDir != "" {
		out = append(out, "--user-data-dir", sockDir)
	}
	for i := 0; i < len(codeArgs); i++ {
		if codeArgs[i] == "--" {
			break
		}
		var step int
		out, step = appendBootstrapFlag(out, codeArgs, i)
		i += step
	}
	return out
}

func appendBootstrapFlag(out, codeArgs []string, i int) ([]string, int) {
	a := codeArgs[i]
	flag, val, eq := strings.Cut(a, "=")
	switch {
	case slices.Contains(ideStartupBoolFlags, flag):
		if !eq || val == "true" || val == "false" {
			return append(out, a), 0
		}
	case slices.Contains(ideStartupOptionalFlags, flag):
		return appendOptionalBootstrapFlag(out, codeArgs, i, flag, eq)
	case slices.Contains(ideStartupValueFlags, flag):
		return appendValueBootstrapFlag(out, codeArgs, i, flag, val, eq)
	}
	return out, 0
}

func appendOptionalBootstrapFlag(out, codeArgs []string, i int, flag string, eq bool) ([]string, int) {
	if eq {
		return append(out, codeArgs[i]), 0
	}
	if i+1 < len(codeArgs) && !strings.HasPrefix(codeArgs[i+1], "-") {
		return append(out, flag, codeArgs[i+1]), 1
	}
	return append(out, flag), 0
}

func appendValueBootstrapFlag(out, codeArgs []string, i int, flag, val string, eq bool) ([]string, int) {
	if eq {
		return append(out, flag+"="+bootstrapFlagValue(flag, val)), 0
	}
	if i+1 < len(codeArgs) && codeArgs[i+1] != "--" {
		return append(out, flag, bootstrapFlagValue(flag, codeArgs[i+1])), 1
	}
	return out, 0
}

func bootstrapFlagValue(flag, val string) string {
	if flag == "--extensions-dir" && val != "" && !filepath.IsAbs(val) {
		if abs, err := filepath.Abs(val); err == nil {
			return abs
		}
	}
	return val
}

// userDataDirArg is the --user-data-dir value in code args before "--", "" for the default instance.
func userDataDirArg(codeArgs []string) string {
	for i, a := range codeArgs {
		if a == "--" {
			break
		}
		if v, ok := strings.CutPrefix(a, "--user-data-dir="); ok {
			return v
		}
		if a == "--user-data-dir" && i+1 < len(codeArgs) {
			return codeArgs[i+1]
		}
	}
	return ""
}

// vsCodeFailover lets the window's token move to a sibling profile of its provider on a 429: an IDE cannot re-route.
func vsCodeFailover(opts agent.LaunchOptions) context.Context {
	ctx := context.Background()
	reg, err := providers.Load()
	if err != nil {
		return ctx
	}
	key := opts.Route.Profile
	if key == "" {
		key = opts.Provider
	}
	if row := reg.Row(key); row != nil {
		ctx = agent.WithAutoFailover(ctx, row.Provider)
	}
	return ctx
}

// stripGatewayEnv drops every AGY_LLM_GATEWAY_* var from env.
func stripGatewayEnv(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, "AGY_LLM_GATEWAY_") })
}

// clearGatewayEnv overrides every known AGY_LLM_GATEWAY_* key to empty so a new window never inherits main's route.
func clearGatewayEnv(env []string) []string {
	out := stripGatewayEnv(env)
	for _, k := range gemini.GatewayEnvKeys {
		out = append(out, k+"=")
	}
	return out
}

// vsCodeFirstParty opens `<cli> --new-window` on the vendor login, clearing gateway vars so nothing inherits from main.
func vsCodeFirstParty(app ideApp, name string, codeArgs []string, dry bool) int {
	bin := app.cliBin()
	argv := append([]string{"--new-window"}, codeArgs...)
	if dry {
		fmt.Printf("binary   %s\nargv     %s\n", bin, strings.Join(argv, " "))
		return 0
	}
	return helptext.Fail("%s vscode: exec %s: %v", name, bin, proc.Exec(bin, argv, clearGatewayEnv(os.Environ())))
}

// vsCodeWindow points plan at `<cli> --new-window`, its gateway token re-signed to app's main process pid.
func vsCodeWindow(app ideApp, plan *agent.Plan, main int, dry bool, codeArgs []string) error {
	if plan.Set["AGY_LLM_GATEWAY_API_KEY"] != "" && !dry {
		if err := gemini.RebindGatewayToken(plan.Set, main); err != nil {
			return err
		}
	}
	plan.Binary = app.cliBin()
	plan.Argv = append([]string{"--new-window"}, codeArgs...)
	return nil
}

// vsCodeOpenNote warns that VS Code only focuses an open folder: two windows on one repo run two agents on it.
func vsCodeOpenNote(name string, codeArgs []string) {
	if slices.ContainsFunc(codeArgs, func(a string) bool { st, err := os.Stat(a); return err == nil && st.IsDir() }) {
		fmt.Fprintf(os.Stderr, "%s vscode: a folder already open keeps its window and route; close it first to "+
			"change the route\n", name)
	}
}

// ideMain is the pid of dataDir's main process ("" = default), 0 if none; queries exact argv via proc.Argv.
func ideMain(app ideApp, dataDir string) int {
	bin := app.mainBin()
	out, err := exec.CommandContext(context.Background(), "ps", "-axo", "pid=,comm=").Output()
	if err != nil {
		return 0
	}
	// An unreadable product.json leaves def "": only a flagless process then matches the default instance.
	def, _ := ideUserDataDir(app, "")
	want := def
	if dataDir != "" {
		want, _ = ideUserDataDir(app, dataDir)
	}
	for line := range strings.Lines(string(out)) {
		pid, comm, _ := strings.Cut(strings.TrimSpace(line), " ")
		if strings.TrimSpace(comm) != bin {
			continue
		}
		n, _ := strconv.Atoi(pid)
		argv, err := proc.Argv(n)
		if err != nil || len(argv) == 0 || !sameInstanceArgv(n, argv[1:], want, def) {
			continue
		}
		return n
	}
	return 0
}

// sameInstanceArgv reports whether pid's argv selects user data dir want; resolves relative paths against pid's cwd.
func sameInstanceArgv(pid int, argv []string, want, def string) bool {
	got := userDataDirArg(argv)
	switch {
	case got == "":
		got = def
	case !filepath.IsAbs(got):
		cwd := procCWD(pid)
		if cwd == "" {
			return false
		}
		got = filepath.Join(cwd, got)
	}
	return paths.SameFile(paths.CanonDeep(got), paths.CanonDeep(want))
}

// procCWD returns pid's current working directory on macOS via lsof; "" when unreadable.
var procCWD = func(pid int) string {
	if pid <= 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn").Output()
	if err != nil {
		return ""
	}
	return parseLsofCWD(out)
}

func parseLsofCWD(out []byte) string {
	for line := range strings.Lines(string(out)) {
		trimmed := strings.TrimRight(line, "\r\n")
		if p, ok := strings.CutPrefix(trimmed, "n"); ok && p != "" {
			return p
		}
	}
	return ""
}

// vsCodeDetach reruns `<agent> vscode --here` in its own session, logging to the state dir.
func vsCodeDetach(name string, args []string) int {
	self, err := os.Executable()
	if err != nil {
		return helptext.Fail("%s vscode: %v", name, err)
	}
	log := filepath.Join(paths.StateDir(), name+"-vscode.log")
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return helptext.Fail("%s vscode: %v", name, err)
	}
	defer f.Close()
	if !proc.SpawnDetached(self, append([]string{name, "vscode", "--here"}, args...), "", f) {
		return helptext.Fail("%s vscode: could not start VS Code", name)
	}
	fmt.Printf("%s vscode: starting VS Code; log %s\n", name, log)
	return 0
}

// warnVersion prints the one-line out-of-bounds warning for an interactive launch of the agent binary at path.
func warnVersion(name, path string, opts agent.LaunchOptions, args []string) {
	if !agent.WantsVersionWarning(opts, args) || !agentVersionTTY() {
		return
	}
	if line := tools.VersionWarning(name, path); line != "" {
		fmt.Fprintln(versionWarnOut, line)
	}
}

// agentVersionTTY and versionWarnOut are the version warning's terminal gate and sink (tests swap them).
var (
	agentVersionTTY           = func() bool { return proc.IsTerminal(os.Stderr) }
	versionWarnOut  io.Writer = os.Stderr
)

// Transfer is `<agent> transfer`: hand the source transcript (default: this repo's newest) to name with note.
func Transfer(name, source, note string, wait bool) int {
	cwd, err := os.Getwd()
	if err != nil {
		return helptext.Fail("%s transfer: %v", name, err)
	}
	src, err := transcript.ResolveSource(source, cwd)
	if err != nil {
		return helptext.Fail("%s transfer: %v", name, err)
	}
	fmt.Fprintf(os.Stderr, "transfer: source %s\n", src)
	prompt, err := transcript.Handoff(src, cwd, note)
	if err != nil {
		return helptext.Fail("%s transfer: %v", name, err)
	}
	code := Cmd(transcript.TransferArgs(name, cwd, prompt, wait))
	if code == 0 && wait {
		if rec, _, err := agent.JobResult(context.Background(), name, cwd, ""); err == nil {
			fprintResumeHint(os.Stdout, name, rec.SessionID)
		}
	}
	return code
}

// fprintResumeHint prints the agent's resume command for a session to w; nothing when it has none.
func fprintResumeHint(w io.Writer, name, sessionID string) {
	s, _ := agent.LookupSchema(name)
	if hint := s.ResumeHint(sessionID); hint != "" {
		fmt.Fprintf(w, "resume: %s\n", hint)
	}
}

// Catalog is bare `<agent> catalog` off Databricks: the agent's own list, behind profile when given, else a note.
func Catalog(name, format, profile string, models func(args []string) int) int {
	s, ok := agent.LookupSchema(name)
	if !ok || !s.External() {
		return helptext.Fail("unknown agent %q", name)
	}
	if s.CLI.CatalogTitle != "" && format == helptext.Text {
		fmt.Println(s.CLI.CatalogTitle)
	}
	switch {
	case s.CLI.ModelsProvider != "":
		reg, err := providers.Load()
		if err != nil {
			return helptext.Fail("%v", err)
		}
		n, err := s.ModelsProfile(reg)
		if err != nil {
			return helptext.Fail("%v", err)
		}
		return models([]string{"--live", "--profile", n, "--format", format})
	case len(s.CLI.ModelsArgv) > 0:
		return Launch(name, modelsLaunchArgs(s.CLI.ModelsArgv, profile))
	}
	fmt.Printf("%s: no model catalog\n", name)
	return 0
}

// modelsLaunchArgs is the launch argv of a models listing: argv, behind --profile when one was asked for.
func modelsLaunchArgs(argv []string, profile string) []string {
	if profile == "" {
		return argv
	}
	return append([]string{"--profile", profile}, argv...)
}

// WireUI installs terminal and secret prompts; cli wires the interactive Databricks login.
func WireUI() {
	agent.StdinIsTerminal = tui.StdinIsTerminal
	agent.PromptSecret = func(name string) (string, error) {
		return tui.Secret("Paste the value for "+name+" (input hidden; empty cancels): ", vault.Preview)
	}
}

// takeoverBrief is the fixed Pi takeover brief: agent, cutoff, the original task, the partial output.
func takeoverBrief(agentName, cut, task string, n int, partial string) string {
	return assets.TakeoverBrief(agentName, cut, task, n, partial)
}
