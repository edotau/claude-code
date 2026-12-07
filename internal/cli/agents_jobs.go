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
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

// cancelOnSignal ends ctx on SIGINT or SIGTERM so agents cancel makes the supervisor write a canceled record.
func cancelOnSignal(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

// waitPoll is how often agents wait and agents cancel re-read the dispatch records.
const waitPoll = time.Second

// dispatchRow is one asked-for dispatch: its record when found, and what the command observed.
type dispatchRow struct {
	ID       string              `json:"id"`
	Status   string              `json:"status"` // the record's status, or not_found
	Note     string              `json:"note,omitempty"`
	Dispatch *subagents.Dispatch `json:"dispatch,omitempty"`
}

const dispatchNotFound = "not_found"

// lookupDispatches matches the wanted IDs against one read of the records, keeping the asked order.
func lookupDispatches(read tree.ReadResult, want []string) []dispatchRow {
	byID := make(map[string]*subagents.Dispatch, len(read.Records))
	for _, rec := range read.Records {
		if rec.Dispatch != nil {
			byID[string(rec.Dispatch.ID)] = rec.Dispatch
		}
	}
	rows := make([]dispatchRow, 0, len(want))
	for _, id := range want {
		row := dispatchRow{ID: id, Status: dispatchNotFound, Dispatch: byID[id]}
		if row.Dispatch != nil {
			row.Status = string(row.Dispatch.Status)
		}
		rows = append(rows, row)
	}
	return rows
}

// msgDispatchTarget turns an @<dispatch id> address into @<agent> (the inbox its holder reads); others pass through.
func msgDispatchTarget(target string) (string, error) {
	id := ids.DispatchID(strings.TrimPrefix(target, "@"))
	if !strings.HasPrefix(target, "@") || !id.IsValid() {
		return target, nil
	}
	dir := dispatchDir()
	d := lookupDispatches(tree.NewReader(dir).Read(), []string{string(id)})[0].Dispatch
	if d == nil {
		return "", fmt.Errorf("no dispatch record %q in %s", id, dir)
	}
	if d.Route.Agent != "" {
		return "@" + string(d.Route.Agent), nil
	}
	return "@" + id.Agent(), nil
}

// settleRunning reports whether any row still runs; a running row whose process is gone is reaped and reads lost.
func settleRunning(rows []dispatchRow, reaper *tree.Reaper) bool {
	pending, reaped := false, false
	for i := range rows {
		d := rows[i].Dispatch
		if d == nil || d.Status != status.DispatchRunning {
			continue
		}
		if proc.Alive(d.PID, d.PIDStart) {
			pending = true
			continue
		}
		if !reaped {
			reaper.Reap()
			reaped = true
		}
		rows[i].Status, rows[i].Note = string(status.DispatchLost), "supervisor process is gone"
	}
	return pending
}

// waitDispatches polls until no wanted dispatch runs or the timeout passes; zero timeout waits for ctx alone.
func waitDispatches(ctx context.Context, dir string, want []string, timeout time.Duration) []dispatchRow {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	reader, reaper := tree.NewReader(dir), tree.NewReaper(dir)
	ticker := time.NewTicker(waitPoll)
	defer ticker.Stop()
	for {
		rows := lookupDispatches(reader.Read(), want)
		if !settleRunning(rows, reaper) {
			return rows
		}
		select {
		case <-ctx.Done():
			for i := range rows {
				if rows[i].Status == string(status.DispatchRunning) {
					rows[i].Note = "still running when the wait ended"
				}
			}
			return rows
		case <-ticker.C:
		}
	}
}

// dispatchEndedOK is the wait verdict: the dispatch finished with status ok.
func dispatchEndedOK(r dispatchRow) bool { return r.Status == string(status.DispatchOK) }

// renderDispatchRows exits 0 only when done holds for every row.
func renderDispatchRows(streams IO, rows []dispatchRow, format string, done func(dispatchRow) bool) int {
	code := ExitOK
	for _, r := range rows {
		if !done(r) {
			code = ExitRuntime
		}
	}
	if format == "json" {
		if jsonCode := writeJSONExit(streams, rows); jsonCode != ExitOK {
			return jsonCode
		}
		return code
	}
	for _, r := range rows {
		agent, detail := "-", r.Note
		if r.Dispatch != nil {
			agent, detail = string(r.Dispatch.Route.Agent), firstNonEmpty(r.Note, r.Dispatch.Error)
		}
		fmt.Fprintln(streams.Out, truncate80(fmt.Sprintf("%-30s %-9s %-9s %s", r.ID, r.Status, agent, detail), 80))
	}
	return code
}

// parseDispatchIDs parses the shared --dir/--timeout/--format flags and wants at least one ID; -1 means ok.
func parseDispatchIDs(name, line string, args []string, streams IO, timeout time.Duration) (dispatchIDArgs, int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a := dispatchIDArgs{}
	fs.StringVar(&a.dir, "dir", dispatchDir(), "dispatch record directory")
	fs.DurationVar(&a.timeout, "timeout", timeout, "how long to wait (0 waits without a limit)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(line))
	if code != -1 {
		return a, code
	}
	if len(pos) == 0 || a.timeout < 0 || (a.format != "text" && a.format != "json") {
		usageLine(line)(streams.Err)
		return a, ExitUsage
	}
	a.ids = pos
	return a, -1
}

type dispatchIDArgs struct {
	dir, format string
	timeout     time.Duration
	ids         []string
}

const agentsWaitLine = "claude-code agents wait [--timeout D] [--dir D] [--format text|json] <id>..."

func runAgentsWait(ctx context.Context, args []string, streams IO) int {
	a, code := parseDispatchIDs("agents wait", agentsWaitLine, args, streams, 30*time.Minute)
	if code != -1 {
		return code
	}
	return renderDispatchRows(streams, waitDispatches(ctx, a.dir, a.ids, a.timeout), a.format, dispatchEndedOK)
}

const agentsCancelLine = "claude-code agents cancel [--timeout D] [--dir D] [--format text|json] <id>..."

// runAgentsCancel signals each live supervisor, then waits up to --timeout for its terminal record.
func runAgentsCancel(ctx context.Context, args []string, streams IO) int {
	a, code := parseDispatchIDs("agents cancel", agentsCancelLine, args, streams, 10*time.Second)
	if code != -1 {
		return code
	}
	rows := lookupDispatches(tree.NewReader(a.dir).Read(), a.ids)
	var signaled []string
	for i := range rows {
		if signalDispatch(&rows[i]) {
			signaled = append(signaled, rows[i].ID)
		}
	}
	if len(signaled) > 0 {
		settled := map[string]dispatchRow{}
		for _, r := range waitDispatches(ctx, a.dir, signaled, a.timeout) {
			settled[r.ID] = r
		}
		for i := range rows {
			if r, ok := settled[rows[i].ID]; ok {
				r.Note = strings.Trim(rows[i].Note+"; "+r.Note, "; ")
				rows[i] = r
			}
		}
	}
	// A dispatch that already ended counts as done; only a missing or still-running one fails the cancel.
	return renderDispatchRows(streams, rows, a.format, func(r dispatchRow) bool {
		return r.Dispatch != nil && r.Status != string(status.DispatchRunning)
	})
}

// signalDispatch sends SIGTERM to a running dispatch's supervisor after re-checking its start token.
func signalDispatch(row *dispatchRow) bool {
	d := row.Dispatch
	switch {
	case d == nil:
		return false
	case d.Status != status.DispatchRunning:
		row.Note = "not running"
		return false
	case !proc.Alive(d.PID, d.PIDStart):
		row.Note = "supervisor process is gone; run agents status --reap"
		return false
	}
	p, err := os.FindProcess(d.PID)
	if err == nil {
		err = p.Signal(syscall.SIGTERM)
	}
	if err != nil {
		row.Note = "signal: " + err.Error()
		return false
	}
	row.Note = fmt.Sprintf("signaled pid %d", d.PID)
	return true
}

// dispatchResult is a record plus the text its events log streamed; the final answer is not stored on disk.
type dispatchResult struct {
	Dispatch *subagents.Dispatch `json:"dispatch"`
	Output   string              `json:"output"`
}

const agentsResultLine = "claude-code agents result [--dir D] [--format text|json] <id>"

func runAgentsResult(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents result", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", dispatchDir(), "dispatch record directory")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(agentsResultLine))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		usageLine(agentsResultLine)(streams.Err)
		return ExitUsage
	}
	row := lookupDispatches(tree.NewReader(*dir).Read(), pos)[0]
	if row.Dispatch == nil {
		return failRuntime(streams, "agents result", fmt.Errorf("no dispatch record %q in %s", pos[0], *dir))
	}
	events := dispatchexec.New(*dir, nil, nil).EventsPath(row.Dispatch.ID)
	out, err := streamedText(events)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents result: %v\n", err)
	}
	return renderDispatchResult(streams, dispatchResult{
		Dispatch: row.Dispatch, Output: firstNonEmpty(out, row.Dispatch.PartialOutput),
	}, *format)
}

// renderDispatchResult exits 0 only for a dispatch that ended ok.
func renderDispatchResult(streams IO, res dispatchResult, format string) int {
	d, code := res.Dispatch, ExitOK
	if d.Status != status.DispatchOK {
		code = ExitRuntime
	}
	if format == "json" {
		if jsonCode := writeJSONExit(streams, res); jsonCode != ExitOK {
			return jsonCode
		}
		return code
	}
	fmt.Fprintln(streams.Out, truncate80(fmt.Sprintf("dispatch: %s  status: %s  agent: %s  model: %s%s",
		d.ID, d.Status, d.Route.Agent, d.Route.Model, exposureNote(d.Route)), 120))
	if d.Error != "" {
		writeLine(streams.Out, textx.WrapIndent(fmt.Sprintf("error (%s): %s", d.ErrorKind, d.Error), 80, 2))
	}
	if d.Plan != nil && len(d.Plan.Hops) > 1 { // a relay's hand-back is this text, so the tries must be in it
		for _, h := range d.Plan.Hops {
			fmt.Fprintf(streams.Out, "  try %d: %s·%s %s: %s\n", h.N, h.Route.Provider, h.Route.Profile, h.Route.Model, h.Reason)
		}
	}
	writeLine(streams.Out, res.Output)
	return code
}

// streamedText joins the text messages of an events log; a missing log means nothing streamed.
func streamedText(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		var env event.StreamEnvelope
		if json.Unmarshal(sc.Bytes(), &env) == nil && env.Kind == subagents.StreamText {
			b.WriteString(env.Text)
		}
	}
	return b.String(), sc.Err()
}

const agentsSyncLine = "claude-code agents sync [--dry-run] [--replace] [--format text|json]"

// runAgentsSync links each skill directory of the config checkout into ~/.agents/skills, which every vendor reads.
func runAgentsSync(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "print the planned links, change nothing")
	replace := fs.Bool("replace", false, "replace links that belong to another install")
	verbose := fs.Bool("verbose", false, "list unchanged and kept skill symlinks")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(agentsSyncLine))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "agents sync", pos, *format); code != -1 {
		return code
	}
	root := paths.ConfigDir()
	links, err := skillLinks(root)
	if err != nil {
		return failRuntime(streams, "agents sync", err)
	}
	steps := install.PlanLinks(root, links, *replace)
	if !*dryRun {
		steps = install.ApplyLinks(ctx, root, links, *replace)
	}
	if step := syncGeminiRules(root, *dryRun); step != nil {
		steps = append(steps, *step)
	}
	exit := ExitOK
	for _, s := range steps {
		if s.Status == install.Failed {
			exit = ExitRuntime
		}
	}
	if *format == "json" {
		if jsonCode := writeJSONExit(streams, nonNilSlice(steps)); jsonCode != ExitOK {
			return jsonCode
		}
		return exit
	}
	formatInstallText(streams.Out, steps, installArgs{dryRun: *dryRun, verbose: *verbose})
	return exit
}

// skillLinks names one link per skill directory (a directory holding SKILL.md) under root/skills.
func skillLinks(root string) ([]install.Link, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	skills := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skills)
	if err != nil {
		return nil, err
	}
	var links []install.Link
	for _, e := range entries {
		dir := filepath.Join(skills, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			continue
		}
		links = append(links, install.Link{Path: filepath.Join(home, ".agents", "skills", e.Name()), Target: dir})
	}
	return links, nil
}

const (
	codemodeEnv      = "CODEMODE"
	agentsCodemodeLn = "claude-code agents codemode [on|off|only|status] [--format text|json]\n" +
		"       claude-code agents codemode --exec < request.json"
)

// scriptRequest is one code-mode tool call, sent on stdin by the codemode mod (schema 1).
type scriptRequest struct {
	Schema    int    `json:"schema"`
	Language  string `json:"language"`
	Script    string `json:"script"`
	TimeoutMS int    `json:"timeout_ms"`
}

// scriptResult is what the mod reads back; a script's own failure is its exit_code, never a CLI error.
type scriptResult struct {
	Schema     int    `json:"schema"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	DurationMS int64  `json:"duration_ms"`
}

const (
	scriptSchema         = 1
	scriptDefaultTimeout = 2 * time.Minute
	scriptMaxTimeout     = 10 * time.Minute
	scriptOutputCap      = 256 << 10 // bytes kept of each stream
)

// scriptInterpreters maps a request language to its interpreter and the flag that takes source text.
var scriptInterpreters = map[string][2]string{
	"bash": {"bash", "-c"}, "python": {"python3", "-c"}, "javascript": {"node", "-e"},
}

// runCodemodeExec runs one script request from stdin and prints its result; the harness, not the mod, owns the shell.
func runCodemodeExec(ctx context.Context, streams IO) int {
	const name = "agents codemode --exec"
	var req scriptRequest
	if err := json.NewDecoder(streams.In).Decode(&req); err != nil {
		return failRuntime(streams, name, fmt.Errorf("read the request from stdin: %w", err))
	}
	interp, known := scriptInterpreters[firstNonEmpty(req.Language, "bash")]
	if req.Schema != scriptSchema || !known || strings.TrimSpace(req.Script) == "" {
		return failRuntime(streams, name, errors.New("want schema 1, language bash|python|javascript and a script"))
	}
	timeout := min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	if timeout <= 0 {
		timeout = scriptDefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	// CODEMODE=on in the child keeps the PATH shim from rewriting commands: a script reads raw output.
	res, err := proc.Run(runCtx, proc.Spec{
		Name: interp[0], Args: []string{interp[1], req.Script}, Env: append(os.Environ(), codemodeEnv+"=on"),
	})
	out := scriptResult{Schema: scriptSchema, ExitCode: res.ExitCode, DurationMS: time.Since(started).Milliseconds()}
	var cutOut, cutErr bool
	out.Stdout, cutOut = capOutput(res.Stdout)
	out.Stderr, cutErr = capOutput(res.Stderr)
	out.Truncated = cutOut || cutErr
	switch {
	case runCtx.Err() != nil:
		out.ExitCode = -1
		out.Stderr = strings.TrimSpace(out.Stderr + "\ntimed out after " + timeout.String())
	case err != nil && res.ExitCode <= 0: // the interpreter never started
		out.ExitCode = -1
		out.Stderr = strings.TrimSpace(out.Stderr + "\n" + err.Error())
	}
	return writeJSONExit(streams, out)
}

// capOutput keeps the first scriptOutputCap bytes of a stream as valid UTF-8 and reports whether it cut any.
func capOutput(b []byte) (string, bool) {
	if len(b) <= scriptOutputCap {
		return string(b), false
	}
	return strings.ToValidUTF8(string(b[:scriptOutputCap]), ""), true
}

// codemodeReport shows the vault pin and this process's CODEMODE; the environment wins when both are set.
type codemodeReport struct {
	Pin    string `json:"pin,omitempty"`
	Pinned bool   `json:"pinned"`
	Env    string `json:"env,omitempty"`
	Active bool   `json:"active"`
	Note   string `json:"note,omitempty"`
}

func runAgentsCodemode(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents codemode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	exec := fs.Bool("exec", false, "run one script request from stdin and print its result as JSON")
	pos, code := parseFlags(fs, args, streams, usageLine(agentsCodemodeLn))
	if code != -1 {
		return code
	}
	if *exec || (len(pos) == 1 && pos[0] == "exec") { // the word is the pre-flag spelling
		return runCodemodeExec(ctx, streams)
	}
	want := "status"
	if len(pos) == 1 {
		want = pos[0]
	}
	if len(pos) > 1 || !slices.Contains([]string{"on", "off", "only", "status"}, want) ||
		(*format != "text" && *format != "json") {
		usageLine(agentsCodemodeLn)(streams.Err)
		return ExitUsage
	}
	report, err := codemodeState(ctx, want)
	if err != nil {
		return failRuntime(streams, "agents codemode", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "codemode: active=%t  pin=%s  env=%s\n",
		report.Active, firstNonEmpty(report.Pin, "-"), firstNonEmpty(report.Env, "-"))
	writeLine(streams.Out, report.Note)
	return ExitOK
}

// codemodeState writes the pin unless want is status; status tolerates a missing vault and reports no pin.
func codemodeState(ctx context.Context, want string) (codemodeReport, error) {
	report := codemodeReport{Env: os.Getenv(codemodeEnv)}
	store, err := openVaultStore(ctx, "")
	if err != nil && want == "status" {
		report.Note = err.Error()
		report.Active = shellwrap.CodeModeOn(report.Env)
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer func() { _ = store.Close() }()
	if want != "status" {
		if err := store.SetEnv(codemodeEnv, want); err != nil {
			return report, err
		}
	}
	if report.Pin, report.Pinned, err = store.GetEnv(codemodeEnv); err != nil {
		return report, err
	}
	report.Active = shellwrap.CodeModeOn(firstNonEmpty(report.Env, report.Pin))
	if report.Env != "" && report.Pinned && report.Env != report.Pin {
		report.Note = "the CODEMODE environment variable overrides the vault pin in this shell"
	}
	return report, nil
}
