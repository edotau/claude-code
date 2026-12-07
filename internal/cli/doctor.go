package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/tui"
	"github.com/edotau/claude-code/internal/observe/audit"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/ops/desktop"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const (
	// hookBinaryLimit is the harness-hook size budget (27 MiB).
	hookBinaryLimit = 27 << 20
	// doctorSSHTimeout is the ssh connect timeout of the tailnet probe; a probe is bounded by twice this.
	doctorSSHTimeout = 2 * time.Second
	maskProbeTimeout = time.Second
)

// NewDoctorVerb returns the top-level "doctor" verb: read-only health checks that report and never fix.
func NewDoctorVerb() Verb {
	return Verb{
		Name:    "doctor",
		Summary: "run read-only health checks, all the default ones or one area",
		Run:     runDoctor,
	}
}

// doctorValueFlags are the doctor flags that take a value, so subcommand detection skips their argument.
var doctorValueFlags = []string{"timeout", "format", "limit", "cell", "runs", "model"}

// doctorAreas are the check groups the help names; each is also the group of at least one check.
var doctorAreas = []helpRow{
	{"agent", "agent CLIs on PATH, their versions and vault agent records"},
	{"git", "current branch, linked worktrees and stale lane branches"},
	{"hooks", "settings.json hook entries against the hook binary, a probe of each event, errors and timings"},
	{"live", "one small dispatch per agent and provider pair that has a route; the one check that starts work"},
	{"mcp", "Claude Code and Desktop MCP server names and transports"},
	{"prompts", "skills, rules/manifest.json and agents, commands, rules docs"},
	{"proxy", "recorded proxy daemon, its /healthz answer and mask.sock"},
	{"secrets", "vault secret and env names, credential-like file names"},
}

func doctorSpec() subVerbSpec {
	return subVerbSpec{
		name:       "doctor",
		synopsis:   []string{"[<area|check|group>...] [flags]", "audit|list [flags]"},
		valueFlags: doctorValueFlags,
		rows:       groupItems("AREAS", doctorAreas),
		commands: []command{
			{name: "audit", group: "REPORTS", summary: "recent typed audit records",
				run: func(_ context.Context, a []string, s IO) int { return runDoctorAudit(a, s) }},
			{name: "list", group: "REPORTS", summary: "print every check, its group and whether bare doctor runs it", run: runDoctorList},
		},
		notes: []string{
			"With no argument the default checks run; an area, check or group name runs",
			"only those (for example: doctor hooks, doctor paths vault, doctor network).",
			"Every check only reads: nothing is fixed, written or started. The one exception is",
			"live, which starts one small dispatch per route and is never part of bare doctor.",
		},
		fallback: runDoctorChecks,
		bare:     true,
	}
}

// runDoctor routes the report-style subcommands; everything else is an area, check or group selection.
func runDoctor(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, doctorSpec())
}

func runDoctorList(ctx context.Context, args []string, streams IO) int {
	return runDoctorChecks(ctx, append([]string{"list"}, args...), streams)
}

func runDoctorChecks(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 5*time.Second, "time limit of each check")
	format := fs.String("format", "text", "output format (text|json)")
	failures := fs.Bool("failures", false, "list open shared failures")
	sample := liveSampleFlags(fs)
	pos, code := parseFlags(fs, args, streams, doctorSpec().withFlags(fs).help)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "doctor", nil, *format); code != -1 {
		return code
	}
	if *failures {
		return runCoordFailLs(ctx, []string{"--format", *format}, streams)
	}
	opts := doctorOptions()
	selected := doctorChecks(opts)
	if len(pos) > 0 {
		all := append(slices.Clone(selected), doctorAreaChecks(opts)...)
		if len(pos) == 1 && pos[0] == "list" {
			return listDoctorChecks(streams, all, len(selected), *format)
		}
		var unknown []string
		if selected, unknown = selectChecks(all, pos); len(unknown) > 0 {
			fmt.Fprintf(streams.Err, "claude-code doctor: unknown area or check %q; areas: %s (see 'claude-code doctor list')\n",
				unknown, doctorAreaNames())
			return ExitUsage
		}
	}
	selected, limit, err := sample(selected, checkTimeout(fs, pos, *timeout))
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code doctor: %v\n", err)
		return ExitUsage
	}
	out := doctorOutput{Report: doctor.Run(ctx, selected, limit)}
	if slices.Contains(pos, "hooks") {
		stats, err := collectHookStats(observeFiles("telemetry"))
		if err != nil {
			return failRuntime(streams, "doctor hooks", err)
		}
		out.Telemetry = &stats
	}
	return writeDoctorOutput(streams, out, *format)
}

// checkTimeout gives the live matrix its own limit unless --timeout was passed: its dispatches outlast 5 s.
func checkTimeout(fs *flag.FlagSet, pos []string, given time.Duration) time.Duration {
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "timeout" })
	if !explicit && slices.Contains(pos, "live") {
		return liveTimeout
	}
	return given
}

// doctorOutput is the check report; the hooks area adds its timing table, which is not a pass or fail row.
type doctorOutput struct {
	doctor.Report
	Telemetry *hooksReport `json:"telemetry,omitempty"`
}

func writeDoctorOutput(streams IO, out doctorOutput, format string) int {
	exit := ExitOK
	if out.Totals[doctor.StatusFail] > 0 {
		exit = ExitRuntime
	}
	if format == "json" {
		if jsonCode := writeJSONExit(streams, out); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	formatDoctorText(streams.Out, out.Report)
	if out.Telemetry != nil {
		fmt.Fprintln(streams.Out)
		formatHooksText(streams.Out, *out.Telemetry)
	}
	return exit
}

func doctorAreaNames() string {
	names := make([]string, 0, len(doctorAreas))
	for _, area := range doctorAreas {
		names = append(names, area.name)
	}
	return strings.Join(names, ", ")
}

// doctorOptions holds no store handle; it copies the vault's env names so the paths check sees PLANS_DIR overrides.
func doctorOptions() doctor.Options {
	opts := doctor.Options{
		ConfigDir: paths.ConfigDir(),
		StateDir:  paths.StateDir(),
		Binaries:  installedBinaries(),
	}
	if store, err := openVaultStore(context.Background(), ""); err == nil {
		opts.VaultEnv, _ = store.AllEnv() // missing env only drops vault overrides from the paths rows
		_ = store.Close()
	}
	opts.RepoRoot = opts.ConfigDir
	if cwd, err := os.Getwd(); err == nil {
		if repo, err := paths.RepoRoot(cwd); err == nil {
			opts.RepoRoot = repo
		}
	}
	return opts
}

// doctorChecks is doctor.Default plus the checks that live above the ops layer's reach: mask and remote.
func doctorChecks(opts doctor.Options) []doctor.Check {
	// ProxyURL stays empty: the recorded daemon's /healthz is checkDaemon's row, and no default port is guessed.
	return append(doctor.Default(opts),
		doctor.NewCheck("daemon", "proxy", checkDaemon),
		doctor.NewCheck("mask", "proxy", checkMask),
		doctor.NewCheck("remote", "network", checkRemote),
		doctor.NewCheck("manifest", "prompts", func(context.Context) []doctor.Finding {
			return checkManifest(filepath.Join(opts.ConfigDir, "rules", "manifest.json"))
		}),
	)
}

// doctorAreaChecks are the checks bare doctor leaves out; naming their area, group or check runs them.
func doctorAreaChecks(opts doctor.Options) []doctor.Check {
	vaultPath := defaultVaultPath("")
	checks := []doctor.Check{
		doctor.NewCheck("hooks", "hooks", func(ctx context.Context) []doctor.Finding {
			home, err := os.UserHomeDir()
			if err != nil {
				return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "home directory unknown", Detail: err.Error()}}
			}
			return doctor.Hooks(filepath.Join(opts.ConfigDir, "settings.json"), home, paths.BuildStamp).Run(ctx)
		}),
		doctor.HookWiring(filepath.Join(opts.ConfigDir, "settings.json"), userHome()),
		doctor.HookProbe(filepath.Join(opts.ConfigDir, "settings.json"), userHome()),
		doctor.NewCheck("hook-errors", "hooks", checkHookErrors),
		doctor.NewCheck("live", "live", checkLive),
		doctor.MCP(doctorMCPSources(opts), opts.RepoRoot, declaredCapabilities()),
		doctor.Repository(opts.RepoRoot),
		doctor.Secrets(vaultPath, opts.ConfigDir),
		doctor.Documents(opts.ConfigDir),
	}
	return append(checks, doctor.Agents(vaultPath)...)
}

// userHome is empty when the home directory is unknown; the hooks check reports that case itself.
func userHome() string {
	home, _ := os.UserHomeDir()
	return home
}

// checkHookErrors counts module errors recorded since the installed hook binary was built; older rows are history.
func checkHookErrors(context.Context) []doctor.Finding {
	hookd := filepath.Join(paths.ConfigDir(), "bin", ".hookd")
	info, err := os.Stat(hookd)
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusSkip, Summary: "hook binary not installed", Detail: hookd}}
	}
	built := info.ModTime()
	var out []doctor.Finding
	for _, file := range observeFiles("telemetry") {
		faults, err := telemetry.NewRecorder(file).HookFaults(built)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.StatusWarn, Summary: "telemetry unreadable: " + file, Detail: err.Error()})
		}
		for _, f := range faults {
			out = append(out, doctor.Finding{
				Status:  doctor.StatusWarn,
				Summary: fmt.Sprintf("%s %s: %s at %s", f.SubKind, f.Name, f.Error, f.Timestamp.Local().Format("01-02 15:04:05")),
				Detail:  f.Detail,
			})
		}
	}
	if len(out) == 0 {
		summary := "no module errors since the hook binary was built, " + built.Local().Format("01-02 15:04")
		return []doctor.Finding{{Status: doctor.StatusOK, Summary: summary}}
	}
	return out
}

// doctorMCPSources lists every file that can declare an MCP server, Claude Desktop's included.
func doctorMCPSources(opts doctor.Options) []doctor.MCPSource {
	sources := []doctor.MCPSource{
		{Name: "Code settings", Path: filepath.Join(opts.ConfigDir, "settings.json")},
		{Name: "Code config", Path: filepath.Join(opts.ConfigDir, ".claude.json")},
		{Name: "Code MCP", Path: filepath.Join(opts.ConfigDir, ".mcp.json")},
	}
	if opts.RepoRoot != opts.ConfigDir {
		sources = append(sources, doctor.MCPSource{Name: "Code project", Path: filepath.Join(opts.RepoRoot, ".mcp.json")})
	}
	// With an explicit config root Claude Code reads no ~/.claude.json, so neither does this inventory.
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		if home, err := os.UserHomeDir(); err == nil {
			sources = append(sources, doctor.MCPSource{Name: "Code home", Path: filepath.Join(home, ".claude.json")})
		}
	}
	if location, err := desktop.Locate(); err == nil {
		sources = append(sources, doctor.MCPSource{Name: "Desktop", Path: location.Path})
	}
	return sources
}

// checkManifest reports whether rules/manifest.json decodes and passes the instruction schema; absent is a skip.
func checkManifest(path string) []doctor.Finding {
	m, err := instruction.LoadManifest(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return []doctor.Finding{{Status: doctor.StatusSkip, Summary: "rules/manifest.json is absent", Detail: path}}
	case err != nil:
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "rules/manifest.json does not parse",
			Detail: err.Error()}}
	}
	return []doctor.Finding{{Status: doctor.StatusOK,
		Summary: fmt.Sprintf("rules/manifest.json parses (schema %d, %d sources)", m.Schema, len(m.Sources))}}
}

// installedBinaries lists the three binaries under their installed names; only .hookd has a size budget.
func installedBinaries() []doctor.Binary {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	dir := filepath.Dir(exe)
	return []doctor.Binary{
		{Path: filepath.Join(dir, "claude-code")},
		{Path: filepath.Join(dir, ".hookd"), MaxBytes: hookBinaryLimit},
		{Path: filepath.Join(dir, ".rtkwrap")},
	}
}

// listDoctorChecks marks the first defaults checks, the ones a bare doctor runs; the rest run when named.
func listDoctorChecks(streams IO, checks []doctor.Check, defaults int, format string) int {
	type row struct {
		Name    string `json:"name"`
		Group   string `json:"group"`
		Default bool   `json:"default"`
	}
	rows := make([]row, 0, len(checks))
	for i, c := range checks {
		rows = append(rows, row{Name: c.Name(), Group: c.Group(), Default: i < defaults})
	}
	if format == "json" {
		return writeJSONExit(streams, rows)
	}
	for _, r := range rows {
		when := "named"
		if r.Default {
			when = "default"
		}
		fmt.Fprintf(streams.Out, "%-14s %-12s %s\n", r.Name, r.Group, when)
	}
	return ExitOK
}

// selectChecks keeps the checks whose name or group was asked for and returns the names that matched nothing.
func selectChecks(checks []doctor.Check, names []string) (selected []doctor.Check, unknown []string) {
	matched := map[string]bool{}
	for _, c := range checks {
		if slices.Contains(names, c.Name()) || slices.Contains(names, c.Group()) {
			selected = append(selected, c)
		}
		matched[c.Name()], matched[c.Group()] = true, true
	}
	for _, n := range names {
		if !matched[n] {
			unknown = append(unknown, n)
		}
	}
	return selected, unknown
}

// checkDaemon reports the recorded proxy daemon: its process and its /healthz answer.
func checkDaemon(ctx context.Context) []doctor.Finding {
	life := &daemon.Lifecycle{StateDir: paths.StateDir()}
	st, err := life.Status(ctx)
	f := doctor.Finding{Status: doctor.StatusOK, Summary: strings.TrimPrefix(formatProxyStatus(st), "proxy: ")}
	switch {
	case err != nil:
		f = doctor.Finding{Status: doctor.StatusFail, Summary: "proxy state unreadable", Detail: err.Error()}
	case !st.Healthy:
		f.Status, f.FixCommand = doctor.StatusWarn, "claude-code gateway proxy --restart"
	}
	return []doctor.Finding{f}
}

// checkMask verifies the built-in scrubber and, when the proxy serves it, the mask.sock round trip.
func checkMask(ctx context.Context) []doctor.Finding {
	sample := "token ghp_" + strings.Repeat("a1B2", 9) // shaped like a GitHub token, built here so no literal exists
	out := make([]doctor.Finding, 0, 2)
	local := redact.NewScrubber().MatchCount(sample)
	builtin := doctor.Finding{Status: doctor.StatusOK, Summary: "built-in scrubber masks a token-shaped sample"}
	if local == 0 {
		builtin = doctor.Finding{Status: doctor.StatusFail, Summary: "built-in scrubber left a token-shaped sample unmasked"}
	}
	out = append(out, builtin)
	sock := maskSockPath()
	if _, err := os.Stat(sock); err != nil {
		return append(out, doctor.Finding{
			Status: doctor.StatusWarn, Summary: "mask.sock is absent; hooks fall back to built-in patterns",
			Detail: sock, FixCommand: "claude-code gateway proxy --restart",
		})
	}
	client := redact.NewMaskClient(sock, maskProbeTimeout)
	defer client.CloseIdleConnections()
	res, err := client.Mask(ctx, sample)
	f := doctor.Finding{Status: doctor.StatusOK, Summary: "mask.sock masks a token-shaped sample", Detail: sock}
	switch {
	case err != nil:
		f = doctor.Finding{Status: doctor.StatusFail, Summary: "mask.sock did not answer", Detail: err.Error()}
	case res.Masked == 0:
		f = doctor.Finding{Status: doctor.StatusWarn, Summary: "mask.sock answered but masked nothing", Detail: sock}
	}
	if f.Status != doctor.StatusOK {
		f.FixCommand = "claude-code gateway proxy --restart"
	}
	return append(out, f)
}

// checkRemote probes ssh on every online tailnet peer; no tailscale is a skip, never a fail.
func checkRemote(ctx context.Context) []doctor.Finding {
	client := remote.New(remote.Options{ConnectTimeout: doctorSSHTimeout})
	machines, err := client.Machines(ctx)
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusSkip, Summary: "tailnet machines unavailable", Detail: err.Error()}}
	}
	targets, _ := probeTargets(machines, nil)
	if len(targets) == 0 {
		return []doctor.Finding{{Status: doctor.StatusOK, Summary: "no online tailnet peer to probe"}}
	}
	results := probeMachines(ctx, client, targets)
	out := make([]doctor.Finding, 0, len(results))
	for _, r := range results {
		f := doctor.Finding{Status: doctor.StatusOK,
			Summary: fmt.Sprintf("ssh %s answered in %dms", r.Machine, r.Elapsed.Milliseconds())}
		if !r.OK {
			f = doctor.Finding{Status: doctor.StatusWarn, Summary: "ssh " + r.Machine + " did not answer", Detail: r.Reason,
				FixCommand: "claude-code remote probe " + r.Machine}
		}
		out = append(out, f)
	}
	return out
}

// doctorBadge pads the status to four columns before painting so colored and plain output align the same.
func doctorBadge(theme ansi.Theme, st doctor.Status) string {
	padded := fmt.Sprintf("%-4s", st)
	switch st {
	case doctor.StatusOK:
		return theme.OK(padded)
	case doctor.StatusWarn:
		return theme.Warn(padded)
	case doctor.StatusFail:
		return theme.Err(padded)
	default:
		return theme.Dim(padded)
	}
}

func formatDoctorText(w io.Writer, report doctor.Report) {
	theme := tui.NewScreen(w).Theme()
	for _, f := range report.Findings {
		fmt.Fprintf(w, "%s %s\n", doctorBadge(theme, f.Status), truncate80(fmt.Sprintf("%-11s %s", f.Check, f.Summary), 75))
		if f.Detail != "" {
			writeLine(w, textx.WrapIndent(f.Detail, 80, 17))
		}
		if f.FixCommand != "" {
			fmt.Fprintln(w, truncate80(strings.Repeat(" ", 17)+"fix: "+f.FixCommand, 80))
		}
	}
	t := report.Totals
	fmt.Fprintf(w, "%s %d  %s %d  %s %d  %s %d  %s\n",
		theme.OK("ok:"), t[doctor.StatusOK], theme.Warn("warn:"), t[doctor.StatusWarn],
		theme.Err("fail:"), t[doctor.StatusFail], theme.Dim("skip:"), t[doctor.StatusSkip],
		theme.Dim(fmt.Sprintf("(%d checks, %s)", len(report.Runs), report.Elapsed.Round(time.Millisecond))))
}

// observeFiles lists <state>/<kind>/*.jsonl and <state>/observe/<kind>/*.jsonl, the day-file layouts writers use.
func observeFiles(kind string) []string {
	var out []string
	for _, dir := range []string{filepath.Join(paths.StateDir(), kind), filepath.Join(paths.StateDir(), "observe", kind)} {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		out = append(out, matches...)
	}
	slices.Sort(out)
	return out
}

// hookStat is one hook module's timings for one event; Bytes is the total context it added.
type hookStat struct {
	Event  string  `json:"event"`
	Module string  `json:"module"`
	Count  int     `json:"count"`
	P50MS  float64 `json:"p50_ms"`
	P95MS  float64 `json:"p95_ms"`
	Bytes  int     `json:"context_bytes"`
	Errors int     `json:"errors"`
	// LastError is the most recent failure's time and scrubbed detail; empty when none carried one.
	LastError string `json:"last_error,omitempty"`
	ms        []float64
}

type hooksReport struct {
	Files     []string    `json:"files"`
	Malformed int         `json:"malformed_lines"`
	Hooks     []*hookStat `json:"hooks"`
	// Sessions are the five sessions hooks injected the most context into; the totals count every session.
	Sessions     []*sessionStat `json:"sessions"`
	SessionCount int            `json:"session_count"`
	ContextBytes int            `json:"session_context_bytes"`
	Repeats      int            `json:"session_repeats"`
}

// sessionStat is what hooks injected into one session; Repeats counts each further offer of an item already offered.
type sessionStat struct {
	Session    string `json:"session"`
	Injections int    `json:"injections"`
	Bytes      int    `json:"context_bytes"`
	Items      int    `json:"items"`
	Repeats    int    `json:"repeats"`
	offered    map[string]bool
}

// sessionRows is how many sessions the summary lists; the totals line covers the rest.
const sessionRows = 5

// addSessionSample folds one hook row into its session; a row with no session id or no context is not an injection.
func addSessionSample(sessions map[string]*sessionStat, e telemetry.Event, items []string) {
	if e.Session == "" || e.Bytes == 0 {
		return
	}
	st := sessions[e.Session]
	if st == nil {
		st = &sessionStat{Session: e.Session, offered: map[string]bool{}}
		sessions[e.Session] = st
	}
	st.Injections++
	st.Bytes += e.Bytes
	for _, item := range items {
		st.Items++
		if st.offered[item] {
			st.Repeats++
		}
		st.offered[item] = true
	}
}

// summarizeSessions sets the totals and keeps the sessions with the most injected bytes.
func summarizeSessions(rep hooksReport, sessions map[string]*sessionStat) hooksReport {
	rep.Sessions, rep.SessionCount = []*sessionStat{}, len(sessions)
	for _, st := range sessions {
		rep.ContextBytes += st.Bytes
		rep.Repeats += st.Repeats
		rep.Sessions = append(rep.Sessions, st)
	}
	slices.SortFunc(rep.Sessions, func(a, b *sessionStat) int {
		if a.Bytes != b.Bytes {
			return b.Bytes - a.Bytes
		}
		return strings.Compare(a.Session, b.Session)
	})
	rep.Sessions = rep.Sessions[:min(len(rep.Sessions), sessionRows)]
	return rep
}

// collectHookStats keeps raw samples across day files so percentiles are exact, not merged per-file estimates.
func collectHookStats(files []string) (hooksReport, error) {
	rep := hooksReport{Files: nonNilStrings(files), Hooks: []*hookStat{}}
	groups := map[[2]string]*hookStat{}
	sessions := map[string]*sessionStat{}
	for _, path := range files {
		bad, err := scanJSONL(path, func(raw []byte) bool {
			var e telemetry.Event
			if json.Unmarshal(raw, &e) != nil {
				return false
			}
			if e.Kind == "hook" {
				var extra struct {
					Items []string `json:"items"`
				}
				_ = json.Unmarshal(raw, &extra)
				addHookSample(groups, e)
				addSessionSample(sessions, e, extra.Items)
			}
			return true
		})
		if err != nil {
			return rep, err
		}
		rep.Malformed += bad
	}
	for _, st := range groups {
		slices.Sort(st.ms)
		st.Count, st.P50MS, st.P95MS = len(st.ms), nearestRank(st.ms, 50), nearestRank(st.ms, 95)
		rep.Hooks = append(rep.Hooks, st)
	}
	slices.SortFunc(rep.Hooks, func(a, b *hookStat) int {
		if a.Event != b.Event {
			return strings.Compare(a.Event, b.Event)
		}
		return strings.Compare(a.Module, b.Module)
	})
	return summarizeSessions(rep, sessions), nil
}

func addHookSample(groups map[[2]string]*hookStat, e telemetry.Event) {
	key := [2]string{e.SubKind, e.Name}
	st := groups[key]
	if st == nil {
		st = &hookStat{Event: e.SubKind, Module: e.Name}
		groups[key] = st
	}
	st.ms = append(st.ms, e.ElapsedMS)
	st.Bytes += e.Bytes
	if e.Error != "" {
		st.Errors++
		if e.Detail != "" { // rows are read oldest first, so the last one kept is the most recent
			st.LastError = e.Timestamp.Local().Format("01-02 15:04") + "  " + e.Detail
		}
	}
}

// nearestRank picks the ceil(n*p/100)-th sorted sample, matching telemetry.Summarize.
func nearestRank(sorted []float64, p int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)*p+99)/100-1]
}

// scanJSONL visits each non-empty line; visit returns false for a malformed line, which is counted, not fatal.
func scanJSONL(path string, visit func([]byte) bool) (malformed int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !visit([]byte(line)) {
			malformed++
		}
	}
	return malformed, sc.Err()
}

func formatHooksText(w io.Writer, rep hooksReport) {
	theme := tui.NewScreen(w).Theme()
	if len(rep.Hooks) == 0 {
		fmt.Fprintln(w, theme.Dim("no hook telemetry under "+filepath.Join(paths.StateDir(), "telemetry")))
		return
	}
	t := ansi.Table{Columns: []string{"EVENT", "MODULE", "COUNT", "P50 MS", "P95 MS", "BYTES", "ERRORS"}, Theme: theme}
	for _, h := range rep.Hooks {
		t.Rows = append(t.Rows, []string{h.Event, h.Module, strconv.Itoa(h.Count),
			strconv.FormatFloat(h.P50MS, 'f', 3, 64), strconv.FormatFloat(h.P95MS, 'f', 3, 64),
			strconv.Itoa(h.Bytes), strconv.Itoa(h.Errors)})
	}
	writeLine(w, t.Render())
	for _, h := range rep.Hooks {
		if h.LastError != "" {
			fmt.Fprintln(w, truncate80(fmt.Sprintf("last error  %s %s  %s", h.Event, h.Module, h.LastError), 160))
		}
	}
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d files, %d malformed lines skipped", len(rep.Files), rep.Malformed)))
	formatSessionsText(w, rep, theme)
}

// formatSessionsText prints the per-session context summary: the number to watch is REPEATS, which should stay 0.
func formatSessionsText(w io.Writer, rep hooksReport, theme ansi.Theme) {
	if rep.SessionCount == 0 {
		return
	}
	fmt.Fprintln(w)
	t := ansi.Table{Columns: []string{"SESSION", "INJECTIONS", "BYTES", "ITEMS", "REPEATS"}, Theme: theme}
	for _, s := range rep.Sessions {
		t.Rows = append(t.Rows, []string{textx.Truncate(s.Session, 8), strconv.Itoa(s.Injections), strconv.Itoa(s.Bytes),
			strconv.Itoa(s.Items), strconv.Itoa(s.Repeats)})
	}
	writeLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d sessions, %d context bytes, %d repeated items (rows before items were recorded count none)",
		rep.SessionCount, rep.ContextBytes, rep.Repeats)))
}

type auditReport struct {
	Files     []string      `json:"files"`
	Malformed int           `json:"malformed_lines"`
	Records   []audit.Entry `json:"records"`
}

func runDoctorAudit(args []string, streams IO) int {
	fs := flag.NewFlagSet("doctor audit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	limit := fs.Int("limit", 20, "most recent records to show (0 = all)")
	pos, code := parseFlags(fs, args, streams, subUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "doctor audit", pos, *format); code != -1 {
		return code
	}
	if *limit < 0 {
		fmt.Fprintln(streams.Err, "claude-code doctor audit: --limit must be >= 0")
		return ExitUsage
	}
	rep, err := collectAudit(observeFiles("audit"), *limit)
	if err != nil {
		return failRuntime(streams, "doctor audit", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, rep)
	}
	formatAuditText(streams.Out, rep)
	return ExitOK
}

// collectAudit merges day files by timestamp and keeps the newest limit records in chronological order.
func collectAudit(files []string, limit int) (auditReport, error) {
	rep := auditReport{Files: nonNilStrings(files), Records: []audit.Entry{}}
	for _, path := range files {
		bad, err := scanJSONL(path, func(raw []byte) bool {
			var e audit.Entry
			if json.Unmarshal(raw, &e) != nil || e.Timestamp.IsZero() {
				return false
			}
			rep.Records = append(rep.Records, e)
			return true
		})
		if err != nil {
			return rep, err
		}
		rep.Malformed += bad
	}
	slices.SortStableFunc(rep.Records, func(a, b audit.Entry) int { return a.Timestamp.Compare(b.Timestamp) })
	if limit > 0 && len(rep.Records) > limit {
		rep.Records = rep.Records[len(rep.Records)-limit:]
	}
	return rep, nil
}

func formatAuditText(w io.Writer, rep auditReport) {
	theme := tui.NewScreen(w).Theme()
	if len(rep.Records) == 0 {
		fmt.Fprintln(w, theme.Dim("no audit records under "+filepath.Join(paths.StateDir(), "audit")))
		return
	}
	t := ansi.Table{Columns: []string{"AT", "ACTION", "ACTOR", "SUBJECT", "DETAIL"}, Theme: theme}
	for _, e := range rep.Records {
		t.Rows = append(t.Rows, []string{e.Timestamp.UTC().Format(time.DateTime), string(e.Action), e.Actor,
			e.Subject, auditDetail(e.Detail)})
	}
	writeLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d records, %d malformed lines skipped", len(rep.Records), rep.Malformed)))
}

// auditDetail renders detail keys in sorted order so the same record always prints the same line.
func auditDetail(d map[string]string) string {
	keys := sortedMapKeys(d)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+d[k])
	}
	return strings.Join(parts, " ")
}
