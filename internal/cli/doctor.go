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
		Summary: "run read-only health checks (paths, vault, proxy, mask, remote)",
		Run:     runDoctor,
	}
}

// doctorValueFlags are the doctor flags that take a value, so subcommand detection skips their argument.
var doctorValueFlags = []string{"timeout", "format", "limit"}

func printDoctorUsage(w io.Writer) {
	writeVerbHelp(w, "claude-code doctor", []string{
		"[<check|group>...] [--timeout 5s] [--format text|json]",
		"hooks [--format text|json]",
		"audit [--limit N] [--format text|json]",
	}, []helpSection{
		{"Subcommands", []helpRow{
			{"list", "print the check names and their groups"},
			{"hooks", "per-event hook count, p50/p95 ms and context bytes"},
			{"audit", "recent typed audit records (default --limit 20)"},
			{"prompts", "validate SKILL.md frontmatter and rules/manifest.json"},
		}},
		{"Flags", []helpRow{
			{"--timeout", "time limit of each check (default 5s)"},
			{"--format", "output format: text or json"},
		}},
	}, []string{
		"With no argument every check runs; a name or group runs only those",
		"(for example: doctor mask, doctor paths vault, doctor network).",
	})
}

// runDoctor routes the report-style subcommands; everything else is a check or group selection.
func runDoctor(ctx context.Context, args []string, streams IO) int {
	switch sub, rest, _ := extractSubcommand(args, doctorValueFlags); sub {
	case "hooks":
		return runDoctorHooks(rest, streams)
	case "audit":
		return runDoctorAudit(rest, streams)
	}
	return runDoctorChecks(ctx, args, streams)
}

func runDoctorChecks(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 5*time.Second, "time limit of each check")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printDoctorUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "doctor", nil, *format); code != -1 {
		return code
	}
	checks := doctorChecks(ctx)
	if len(pos) == 1 && pos[0] == "list" {
		return listDoctorChecks(streams, checks, *format)
	}
	selected, unknown := selectChecks(checks, pos)
	if len(unknown) > 0 {
		fmt.Fprintf(streams.Err, "claude-code doctor: unknown check or group %q (see 'claude-code doctor list')\n", unknown)
		return ExitUsage
	}
	report := doctor.Run(ctx, selected, *timeout)
	exit := ExitOK
	if report.Totals[doctor.StatusFail] > 0 {
		exit = ExitRuntime
	}
	if *format == "json" {
		if jsonCode := writeJSONExit(streams, report); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	formatDoctorText(streams.Out, report)
	return exit
}

// doctorChecks is doctor.Default plus the checks that live above the ops layer's reach: mask and remote.
func doctorChecks(ctx context.Context) []doctor.Check {
	opts := doctor.Options{
		ConfigDir: paths.ConfigDir(),
		StateDir:  paths.StateDir(),
		Binaries:  installedBinaries(),
	}
	if cwd, err := os.Getwd(); err == nil {
		if repo, err := paths.RepoRoot(cwd); err == nil {
			opts.RepoRoot = repo
		}
	}
	if store, err := openVaultStore(ctx, ""); err == nil {
		opts.VaultEnv, _ = store.AllEnv()
		_ = store.Close()
	}
	// ProxyURL stays empty: doctor.Proxy asks /health, the daemon answers /healthz, so checkDaemon reports it.
	return append(doctor.Default(opts),
		doctor.NewCheck("daemon", "proxy", checkDaemon),
		doctor.NewCheck("mask", "proxy", checkMask),
		doctor.NewCheck("remote", "network", checkRemote),
		doctor.NewCheck("manifest", "prompts", func(context.Context) []doctor.Finding {
			return checkManifest(filepath.Join(opts.ConfigDir, "rules", "manifest.json"))
		}),
	)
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

func listDoctorChecks(streams IO, checks []doctor.Check, format string) int {
	type row struct {
		Name  string `json:"name"`
		Group string `json:"group"`
	}
	rows := make([]row, 0, len(checks))
	for _, c := range checks {
		rows = append(rows, row{Name: c.Name(), Group: c.Group()})
	}
	if format == "json" {
		return writeJSONExit(streams, rows)
	}
	for _, r := range rows {
		fmt.Fprintf(streams.Out, "%-14s %s\n", r.Name, r.Group)
	}
	return ExitOK
}

// selectChecks keeps checks whose name or group was asked for; no names keeps all.
func selectChecks(checks []doctor.Check, names []string) (selected []doctor.Check, unknown []string) {
	if len(names) == 0 {
		return checks, nil
	}
	matched := map[string]bool{}
	for _, c := range checks {
		byName, byGroup := slices.Contains(names, c.Name()), slices.Contains(names, c.Group())
		if byName || byGroup {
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

// helpRow is one command or flag line of a colored verb help screen.
type helpRow struct{ name, summary string }

// helpSection is a heading over its rows.
type helpSection struct {
	title string
	rows  []helpRow
}

const (
	helpWidth   = 80
	helpNameCol = 12
)

// writeVerbHelp themes help by w's TTY/NO_COLOR policy; text is cut before painting so no line passes 80 columns.
func writeVerbHelp(w io.Writer, prog string, usages []string, sections []helpSection, notes []string) {
	theme := tui.NewScreen(w).Theme()
	room := helpWidth - len("usage: ") - len(prog) - 1
	for i, u := range usages {
		label := "usage:"
		if i > 0 {
			label = "      "
		}
		fmt.Fprintf(w, "%s %s %s\n", theme.Bold(label), theme.Cyan(prog), truncate80(u, room))
	}
	for _, sec := range sections {
		fmt.Fprintf(w, "\n%s\n", theme.Heading(sec.title+":"))
		for _, r := range sec.rows {
			name := fmt.Sprintf("%-*s", helpNameCol, r.name)
			fmt.Fprintf(w, "  %s %s\n", theme.Cyan(name), truncate80(r.summary, helpWidth-3-len(name)))
		}
	}
	if len(notes) > 0 {
		fmt.Fprintln(w)
	}
	for _, n := range notes {
		fmt.Fprintln(w, theme.Dim("  "+truncate80(n, helpWidth-2)))
	}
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
	ms     []float64
}

type hooksReport struct {
	Files     []string    `json:"files"`
	Malformed int         `json:"malformed_lines"`
	Hooks     []*hookStat `json:"hooks"`
}

func runDoctorHooks(args []string, streams IO) int {
	fs := flag.NewFlagSet("doctor hooks", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, printDoctorUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "doctor hooks", pos, *format); code != -1 {
		return code
	}
	rep, err := collectHookStats(observeFiles("telemetry"))
	if err != nil {
		return failRuntime(streams, "doctor hooks", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, rep)
	}
	formatHooksText(streams.Out, rep)
	return ExitOK
}

// collectHookStats keeps raw samples across day files so percentiles are exact, not merged per-file estimates.
func collectHookStats(files []string) (hooksReport, error) {
	rep := hooksReport{Files: nonNilStrings(files), Hooks: []*hookStat{}}
	groups := map[[2]string]*hookStat{}
	for _, path := range files {
		bad, err := scanJSONL(path, func(raw []byte) bool {
			var e telemetry.Event
			if json.Unmarshal(raw, &e) != nil {
				return false
			}
			if e.Kind == "hook" {
				addHookSample(groups, e)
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
	return rep, nil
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
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d files, %d malformed lines skipped", len(rep.Files), rep.Malformed)))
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
	pos, code := parseFlags(fs, args, streams, printDoctorUsage)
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
