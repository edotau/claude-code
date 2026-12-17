package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/observe/audit"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/verb"
)

// NewDoctorVerb returns the top-level "doctor" verb: read-only health checks that report and never fix.
func NewDoctorVerb() verb.Verb {
	return verb.Verb{
		Name:    "doctor",
		Summary: "run read-only health checks, all the default ones or one area",
		Run:     runDoctor,
	}
}

// doctorValueFlags are the doctor flags that take a value, so subcommand detection skips their argument.
var doctorValueFlags = []string{"timeout", "format", "limit", "cell", "runs", "model"}

// doctorAreas are the check groups the help names; each is also the group of at least one check.
var doctorAreas = []verb.HelpRow{
	{Name: "agent", Summary: "agent CLIs on PATH, their versions and vault agent records"},
	{Name: "config", Summary: "settings.json and agents/*.md typed roster frontmatter"},
	{Name: "decisions", Summary: "embedded System One contracts, loopback Open-Jev health and option-order stability"},
	{Name: "git", Summary: "current branch, linked worktrees and stale lane branches"},
	{Name: "hooks", Summary: "settings.json and agent hook files against the hook binary, a probe of each event, errors and timings"},
	{Name: "live", Summary: "one read-only code question per agent and provider pair with a route"},
	{Name: "mcp", Summary: "Claude Code and Desktop MCP server names and transports"},
	{Name: "prompts", Summary: "skills, rules/manifest.json and commands, rules docs"},
	{Name: "proxy", Summary: "recorded proxy daemon, its /healthz answer and mask.sock"},
	{Name: "smoke", Summary: "the dispatch paths end to end on real models in temp repositories (5 to 10 minutes); run it after a change to them"},
	{Name: "vault", Summary: "vault store health, secret and env names, credential-like file names"},
}

func doctorSpec() verb.Spec {
	return verb.Spec{
		Name:       "doctor",
		Synopsis:   []string{"[<area|check|group>...] [flags]", "audit|list [flags]"},
		ValueFlags: doctorValueFlags,
		Rows:       verb.GroupItems("AREAS", doctorAreas),
		Commands: []verb.Command{
			{Name: "audit", Group: "REPORTS", Summary: "recent typed audit records",
				Run: func(_ context.Context, a []string, s verb.IO) int { return runDoctorAudit(a, s) }},
			{Name: "list", Group: "REPORTS", Summary: "print every check, its group and whether bare doctor runs it", Run: runDoctorList},
		},
		Notes: []string{
			"With no argument the default checks run; an area, check or group name runs",
			"only those (for example: doctor hooks, doctor paths vault, doctor network).",
			"Every check only reads: nothing is fixed, written or started. The exceptions are",
			"live, one small dispatch per route, and smoke, which has agents edit programs in temp",
			"repositories; neither is part of bare doctor.",
		},
		Fallback: runDoctorChecks,
		Bare:     true,
	}
}

// runDoctor routes the report-style subcommands; everything else is an area, check or group selection.
func runDoctor(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, doctorSpec())
}

func runDoctorList(ctx context.Context, args []string, streams verb.IO) int {
	return runDoctorChecks(ctx, append([]string{"list"}, args...), streams)
}

func runDoctorChecks(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 5*time.Second, "time limit of each check")
	format := fs.String("format", "text", "output format (text|json)")
	all := fs.Bool("all", false, "print ok rows too when stdout is not a terminal")
	sample := liveSampleFlags(fs)
	pos, code := verb.ParseFlags(fs, args, streams, doctorSpec().WithFlags(fs).Help)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "doctor", nil, *format); code != -1 {
		return code
	}
	opts := doctorOptions()
	selected := doctorChecks(opts)
	hookTelemetry := doctor.NewHookTelemetry(doctor.ObserveFiles("telemetry"),
		filepath.Join(paths.ConfigDir(), "bin", ".hookd"))
	if len(pos) > 0 {
		all := append(slices.Clone(selected), doctorAreaChecks(opts, hookTelemetry)...)
		if len(pos) == 1 && pos[0] == "list" {
			return listDoctorChecks(streams, all, len(selected), *format)
		}
		var unknown []string
		if selected, unknown = doctor.SelectChecks(all, pos); len(unknown) > 0 {
			fmt.Fprintf(streams.Err, "claude-code doctor: unknown area or check %q; areas: %s (see 'claude-code doctor list')\n",
				unknown, doctorAreaNames())
			return verb.ExitUsage
		}
	}
	selected, limit, err := sample(selected, checkTimeout(fs, pos, *timeout))
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code doctor: %v\n", err)
		return verb.ExitUsage
	}
	out := doctor.Output{Report: doctor.Run(ctx, selected, limit)}
	if slices.Contains(pos, "hooks") {
		stats, err := hookTelemetry.Report()
		if err != nil {
			return verb.FailRuntime(streams, "doctor hooks", err)
		}
		out.Telemetry = &stats
	}
	return writeDoctorOutput(streams, out, *format, *all || ansi.IsTTY(streams.Out))
}

// checkTimeout gives live and smoke their own limits unless --timeout was passed: their dispatches outlast 5 s.
func checkTimeout(fs *flag.FlagSet, pos []string, given time.Duration) time.Duration {
	explicit := false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "timeout" })
	if !explicit && slices.Contains(pos, "live") {
		return doctor.LiveTimeout
	}
	if !explicit && slices.Contains(pos, "smoke") {
		return doctor.SmokeTimeout
	}
	return given
}

// writeDoctorOutput prints ok rows only when showOK is set; a pipe gets the rows to act on and the totals line.
func writeDoctorOutput(streams verb.IO, out doctor.Output, format string, showOK bool) int {
	exit := verb.ExitOK
	if out.Totals[doctor.StatusFail] > 0 {
		exit = verb.ExitRuntime
	}
	if format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, out); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return exit
	}
	formatDoctorText(streams.Out, out.Report, showOK)
	if out.Telemetry != nil {
		fmt.Fprintln(streams.Out)
		formatHooksText(streams.Out, *out.Telemetry)
	}
	return exit
}

func doctorAreaNames() string {
	names := make([]string, 0, len(doctorAreas))
	for _, area := range doctorAreas {
		names = append(names, area.Name)
	}
	return strings.Join(names, ", ")
}

// doctorOptions holds no store handle; it copies the vault's env names so the paths check sees PLANS_DIR overrides.
func doctorOptions() doctor.Options {
	opts := doctor.Options{
		ConfigDir: paths.ConfigDir(),
		StateDir:  paths.StateDir(),
		Binaries:  doctor.InstalledBinaries(),
	}
	if store, err := gateway.OpenVaultReadOnly(context.Background(), ""); err == nil {
		opts.VaultEnv, _ = store.AllEnv()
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
	return append(doctor.Default(opts),
		doctor.NewCheck("daemon", "proxy", checkDaemon),
		doctor.NewCheck("mask", "proxy", checkMask),
		doctor.NewCheck("remote", "network", doctor.CheckRemote),
		doctor.NewCheck("manifest", "prompts", func(context.Context) []doctor.Finding {
			return doctor.CheckManifest(filepath.Join(opts.ConfigDir, "rules", "manifest.json"))
		}),
		doctor.NewCheck("agent-sync", "config", checkAgentSync),
		doctor.NewCheck("agent-setup", "config", checkAgentSetup),
		doctor.NewCheck("model-windows", "config", checkModelWindows),
		doctor.NewCheck("ctxstore", "config", func(ctx context.Context) []doctor.Finding {
			return checkCtxStore(ctx, opts.StateDir)
		}),
	)
}

// doctorAreaChecks are the checks bare doctor leaves out; naming their area, group or check runs them.
func doctorAreaChecks(opts doctor.Options, hookTelemetry *doctor.HookTelemetry) []doctor.Check {
	vaultPath := gateway.DefaultVaultPath("")
	checks := []doctor.Check{
		doctor.NewCheck("hooks", "hooks", func(ctx context.Context) []doctor.Finding {
			home, err := os.UserHomeDir()
			if err != nil {
				return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "home directory unknown", Detail: err.Error()}}
			}
			return doctor.Hooks(filepath.Join(opts.ConfigDir, "settings.json"), home, paths.BuildStamp).Run(ctx)
		}),
		doctor.HookWiring(filepath.Join(opts.ConfigDir, "settings.json"), doctor.UserHome()),
		doctor.HookProbe(filepath.Join(opts.ConfigDir, "settings.json"), doctor.UserHome()),
		doctor.NewCheck("hook-errors", "hooks", hookTelemetry.Errors),
		doctor.NewCheck("hook-latency", "hooks", hookTelemetry.Latency),
		doctor.NewCheck("agent-hooks", "hooks", checkAgentHooks),
		doctor.NewCheck("live", "live", checkLive),
		doctor.NewCheck("smoke", "smoke", checkSmoke),
		doctor.MCP(doctor.MCPSources(opts), opts.RepoRoot, gateway.DeclaredCapabilities()),
		doctor.Repository(opts.RepoRoot),
		doctor.Secrets(vaultPath, opts.ConfigDir),
		doctor.Documents(opts.ConfigDir),
	}
	return append(checks, doctor.Agents(vaultPath)...)
}

// checkAgentHooks plans the other agents' hook files and reports each as current or out of date; it writes nothing.
func checkAgentHooks(ctx context.Context) []doctor.Finding {
	root, binDir, err := installedHome()
	var steps []install.Step
	if err == nil {
		steps, err = agentHookSteps(ctx, root, binDir, "all", true)
	}
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "agent hook files not checked", Detail: err.Error()}}
	}
	var out []doctor.Finding
	for _, s := range steps {
		f := doctor.Finding{Status: doctor.StatusOK, Summary: s.Name + ": hook file is current", Detail: s.Path}
		if s.Status != install.Unchanged {
			f.Status, f.Summary = doctor.StatusWarn, s.Name+": hook file is missing or out of date"
			f.FixCommand = "claude-code agents sync --agent " + s.Name
		}
		out = append(out, f)
	}
	return out
}

// checkModelWindows names catalog models with no context window: each agent then sizes them at a default of its own.
func checkModelWindows(ctx context.Context) []doctor.Finding {
	store, err := gateway.OpenVaultReadOnly(ctx, "")
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "model windows not checked", Detail: err.Error()}}
	}
	defer func() { _ = store.Close() }()
	cat, err := gateway.LoadModelCatalog(store)
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "model windows not checked", Detail: err.Error()}}
	}
	var unsized []string
	for _, id := range cat.IDs() {
		if meta, _ := cat.Lookup(id); meta.ContextWindow == 0 {
			unsized = append(unsized, string(id))
		}
	}
	if len(unsized) == 0 {
		return []doctor.Finding{{Status: doctor.StatusOK, Summary: fmt.Sprintf("all %d catalog models name a context window", len(cat.IDs()))}}
	}
	return []doctor.Finding{{Status: doctor.StatusWarn, Summary: fmt.Sprintf("%d catalog model(s) name no context window", len(unsized)),
		Detail: strings.Join(unsized, ", ")}}
}

// checkAgentSync dry-runs SyncAgentHarnessWith and reports any drifted instruction, subagent, rule, MCP, or shim file.
func checkAgentSync(ctx context.Context) []doctor.Finding {
	root, binDir, err := installedHome()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusWarn, Summary: "agent sync not checked", Detail: err.Error()}}
	}
	steps := install.SyncAgentHarnessWith(root, binDir, filepath.Join(root, "state", "backups", "settings"), "all", true)
	steps = append(steps, syncDatabricksVendorSteps(ctx, "all", true, false)...)
	var drifted []string
	for _, s := range steps {
		switch s.Status {
		case install.Unchanged, install.Kept, install.Keep, install.Skipped:
			continue
		default:
			drifted = append(drifted, s.Name+" ("+s.Path+")")
		}
	}
	if len(drifted) == 0 {
		return []doctor.Finding{{Status: doctor.StatusOK, Summary: fmt.Sprintf("agent sync current (%d targets)", len(steps))}}
	}
	return []doctor.Finding{{
		Status:     doctor.StatusWarn,
		Summary:    fmt.Sprintf("%d agent sync target(s) out of date", len(drifted)),
		Detail:     strings.Join(drifted, ", "),
		FixCommand: "claude-code agents sync",
	}}
}

// listDoctorChecks marks the first defaults checks, the ones a bare doctor runs; the rest run when named.
func listDoctorChecks(streams verb.IO, checks []doctor.Check, defaults int, format string) int {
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
		return verb.WriteJSONExit(streams, rows)
	}
	for _, r := range rows {
		when := "named"
		if r.Default {
			when = "default"
		}
		fmt.Fprintf(streams.Out, "%-14s %-12s %s\n", r.Name, r.Group, when)
	}
	return verb.ExitOK
}

func formatDoctorText(w io.Writer, report doctor.Report, showOK bool) {
	theme := ansi.ThemeFor(w)
	for _, f := range report.Findings {
		if f.Status == doctor.StatusOK && !showOK {
			continue
		}
		fmt.Fprintf(w, "%s %s\n", doctor.Badge(theme, f.Status), textx.Truncate(fmt.Sprintf("%-11s %s", f.Check, f.Summary), 75))
		if f.Detail != "" {
			verb.WriteLine(w, textx.WrapIndent(f.Detail, 80, 17))
		}
		if f.FixCommand != "" {
			fmt.Fprintln(w, textx.Truncate(strings.Repeat(" ", 17)+"fix: "+f.FixCommand, 80))
		}
	}
	t := report.Totals
	fmt.Fprintf(w, "%s %d  %s %d  %s %d  %s %d  %s\n",
		theme.OK("ok:"), t[doctor.StatusOK], theme.Warn("warn:"), t[doctor.StatusWarn],
		theme.Err("fail:"), t[doctor.StatusFail], theme.Dim("skip:"), t[doctor.StatusSkip],
		theme.Dim(fmt.Sprintf("(%d checks, %s)", len(report.Runs), report.Elapsed.Round(time.Millisecond))))
}

func formatHooksText(w io.Writer, rep doctor.HooksReport) {
	theme := ansi.ThemeFor(w)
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
	verb.WriteLine(w, t.Render())
	for _, h := range rep.Hooks {
		if h.LastError != "" {
			fmt.Fprintln(w, textx.Truncate(fmt.Sprintf("last error  %s %s  %s", h.Event, h.Module, h.LastError), 160))
		}
	}
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d files, %d malformed lines skipped", len(rep.Files), rep.Malformed)))
	formatSessionsText(w, rep, theme)
}

// formatSessionsText prints the per-session context summary: the number to watch is REPEATS, which should stay 0.
func formatSessionsText(w io.Writer, rep doctor.HooksReport, theme ansi.Theme) {
	if rep.SessionCount == 0 {
		return
	}
	fmt.Fprintln(w)
	t := ansi.Table{Columns: []string{"SESSION", "INJECTIONS", "BYTES", "ITEMS", "REPEATS"}, Theme: theme}
	for _, s := range rep.Sessions {
		t.Rows = append(t.Rows, []string{textx.Truncate(s.Session, 8), strconv.Itoa(s.Injections), strconv.Itoa(s.Bytes),
			strconv.Itoa(s.Items), strconv.Itoa(s.Repeats)})
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d sessions, %d context bytes, %d repeated items (rows before items were recorded count none)",
		rep.SessionCount, rep.ContextBytes, rep.Repeats)))
}

func runDoctorAudit(args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("doctor audit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	limit := fs.Int("limit", 20, "most recent records to show (0 = all)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "doctor audit", pos, *format); code != -1 {
		return code
	}
	if *limit < 0 {
		fmt.Fprintln(streams.Err, "claude-code doctor audit: --limit must be >= 0")
		return verb.ExitUsage
	}
	rep, err := collectAudit(doctor.ObserveFiles("audit"), *limit)
	if err != nil {
		return verb.FailRuntime(streams, "doctor audit", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	formatAuditText(streams.Out, rep)
	return verb.ExitOK
}

// collectAudit merges day files by timestamp and keeps the newest limit records in chronological order.
func collectAudit(files []string, limit int) (doctor.AuditReport, error) {
	rep := doctor.AuditReport{Files: verb.NonNilSlice(files), Records: []audit.Entry{}}
	for _, path := range files {
		bad, err := doctor.ScanJSONL(path, func(raw []byte) bool {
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

func formatAuditText(w io.Writer, rep doctor.AuditReport) {
	theme := ansi.ThemeFor(w)
	if len(rep.Records) == 0 {
		fmt.Fprintln(w, theme.Dim("no audit records under "+filepath.Join(paths.StateDir(), "audit")))
		return
	}
	t := ansi.Table{Columns: []string{"AT", "ACTION", "ACTOR", "SUBJECT", "DETAIL"}, Theme: theme}
	for _, e := range rep.Records {
		t.Rows = append(t.Rows, []string{e.Timestamp.UTC().Format(time.DateTime), string(e.Action), e.Actor,
			e.Subject, doctor.AuditDetail(e.Detail)})
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d records, %d malformed lines skipped", len(rep.Records), rep.Malformed)))
}

// checkMask verifies the built-in scrubber and, when the proxy serves it, the mask.sock round trip.
func checkMask(ctx context.Context) []doctor.Finding {
	sample := "token ghp_" + strings.Repeat("a1B2", 9)
	out := make([]doctor.Finding, 0, 2)
	local := redact.NewScrubber().MatchCount(sample)
	builtin := doctor.Finding{Status: doctor.StatusOK, Summary: "built-in scrubber masks a token-shaped sample"}
	if local == 0 {
		builtin = doctor.Finding{Status: doctor.StatusFail, Summary: "built-in scrubber left a token-shaped sample unmasked"}
	}
	out = append(out, builtin)
	sock := gateway.MaskSockPath()
	if _, err := os.Stat(sock); err != nil {
		return append(out, doctor.Finding{
			Status: doctor.StatusWarn, Summary: "mask.sock is absent; hooks fall back to built-in patterns",
			Detail: sock, FixCommand: "claude-code gateway proxy --restart",
		})
	}
	client := redact.NewMaskClient(sock, doctor.MaskProbeTimeout)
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

// checkCtxStore probes SQLite Porter+Trigram FTS5 support and read-only health of an existing context.db.
func checkCtxStore(ctx context.Context, stateDir string) []doctor.Finding {
	if err := ctxstore.ProbeFTS5(ctx); err != nil {
		return []doctor.Finding{{
			Status:  doctor.StatusFail,
			Summary: "SQLite FTS5 Porter/Trigram probe failed",
			Detail:  err.Error(),
		}}
	}
	dbPath := ctxstore.DefaultDBPath(stateDir)
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return []doctor.Finding{{
			Status:  doctor.StatusOK,
			Summary: "FTS5 Porter+Trigram ready (context.db created on first use)",
			Detail:  dbPath,
		}}
	}
	st, err := ctxstore.OpenReadOnly(ctx, ctxstore.Options{StateDir: stateDir, DBPath: dbPath})
	if err != nil {
		return []doctor.Finding{{
			Status:     doctor.StatusWarn,
			Summary:    "context.db could not be opened read-only",
			Detail:     err.Error(),
			FixCommand: "claude-code ctx stats",
		}}
	}
	defer func() { _ = st.Close() }()
	h := st.Health(ctx)
	if h.FTS5Porter && h.FTS5Trigram && h.SchemaVersion > 0 && h.SchemaVersion < ctxstore.DatabaseSchemaVersion {
		return []doctor.Finding{{Status: doctor.StatusWarn,
			Summary:    fmt.Sprintf("context.db schema %d needs upgrade to %d", h.SchemaVersion, ctxstore.DatabaseSchemaVersion),
			Detail:     "Opening the current harness context store upgrades it without deleting sources; restart older MCP processes.",
			FixCommand: "claude-code ctx stats"}}
	}
	if !h.OK {
		return []doctor.Finding{{
			Status:  doctor.StatusFail,
			Summary: fmt.Sprintf("context.db unhealthy (schema=%d porter=%t trigram=%t)", h.SchemaVersion, h.FTS5Porter, h.FTS5Trigram),
			Detail:  h.Error,
		}}
	}
	return []doctor.Finding{{
		Status:  doctor.StatusOK,
		Summary: fmt.Sprintf("context.db healthy (%d sources, %d chunks, %s)", h.SourcesCount, h.ChunksCount, ctxstore.FormatBytes(h.DBSizeBytes)),
		Detail:  dbPath,
	}}
}
