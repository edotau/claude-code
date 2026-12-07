package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
	"github.com/edotau/claude-code/internal/verb"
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
func renderDispatchRows(streams verb.IO, rows []dispatchRow, format string, done func(dispatchRow) bool) int {
	code := verb.ExitOK
	for _, r := range rows {
		if !done(r) {
			code = verb.ExitRuntime
		}
	}
	if format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, rows); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return code
	}
	for _, r := range rows {
		agent, detail := "-", r.Note
		if r.Dispatch != nil {
			agent, detail = string(r.Dispatch.Route.Agent), cmp.Or(r.Note, r.Dispatch.Error)
		}
		fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("%-30s %-9s %-9s %s", r.ID, r.Status, agent, detail), 80))
	}
	return code
}

// parseDispatchIDs parses the shared --dir/--timeout/--format flags and wants at least one ID; -1 means ok.
func parseDispatchIDs(name, line string, args []string, streams verb.IO, timeout time.Duration) (dispatchIDArgs, int) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a := dispatchIDArgs{}
	fs.StringVar(&a.dir, "dir", DispatchDir(), "dispatch record directory")
	fs.DurationVar(&a.timeout, "timeout", timeout, "how long to wait (0 waits without a limit)")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(line))
	if code != -1 {
		return a, code
	}
	if len(pos) == 0 || a.timeout < 0 || (a.format != "text" && a.format != "json") {
		verb.UsageLine(line)(streams.Err)
		return a, verb.ExitUsage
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

func runAgentsWait(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseDispatchIDs("agents wait", agentsWaitLine, args, streams, 30*time.Minute)
	if code != -1 {
		return code
	}
	return renderDispatchRows(streams, waitDispatches(ctx, a.dir, a.ids, a.timeout), a.format, dispatchEndedOK)
}

const agentsCancelLine = "claude-code agents cancel [--timeout D] [--dir D] [--format text|json] <id>..."

// runAgentsCancel signals each live supervisor, then waits up to --timeout for its terminal record.
func runAgentsCancel(ctx context.Context, args []string, streams verb.IO) int {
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

func runAgentsResult(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents result", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", DispatchDir(), "dispatch record directory")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsResultLine))
	if code != -1 {
		return code
	}
	if len(pos) != 1 || (*format != "text" && *format != "json") {
		verb.UsageLine(agentsResultLine)(streams.Err)
		return verb.ExitUsage
	}
	row := lookupDispatches(tree.NewReader(*dir).Read(), pos)[0]
	if row.Dispatch == nil {
		return verb.FailRuntime(streams, "agents result", fmt.Errorf("no dispatch record %q in %s", pos[0], *dir))
	}
	events := dispatchexec.New(*dir, nil, nil).EventsPath(row.Dispatch.ID)
	out, err := streamedText(events)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents result: %v\n", err)
	}
	return renderDispatchResult(streams, dispatchResult{
		Dispatch: row.Dispatch, Output: cmp.Or(out, row.Dispatch.PartialOutput),
	}, *format)
}

// renderDispatchResult exits 0 only for a dispatch that ended ok.
func renderDispatchResult(streams verb.IO, res dispatchResult, format string) int {
	d, code := res.Dispatch, verb.ExitOK
	if d.Status != status.DispatchOK {
		code = verb.ExitRuntime
	}
	if format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, res); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return code
	}
	fmt.Fprintln(streams.Out, textx.Truncate(fmt.Sprintf("dispatch: %s  status: %s  agent: %s  model: %s%s",
		d.ID, d.Status, d.Route.Agent, d.Route.Model, exposureNote(d.Route)), 120))
	if d.Error != "" {
		verb.WriteLine(streams.Out, textx.WrapIndent(fmt.Sprintf("error (%s): %s", d.ErrorKind, d.Error), 80, 2))
	}
	if d.Plan != nil && len(d.Plan.Hops) > 1 { // a relay's hand-back is this text, so the tries must be in it
		for _, h := range d.Plan.Hops {
			fmt.Fprintf(streams.Out, "  try %d: %s·%s %s: %s\n", h.N, h.Route.Provider, h.Route.Profile, h.Route.Model, h.Reason)
		}
	}
	verb.WriteLine(streams.Out, res.Output)
	return code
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
func runCodemodeExec(ctx context.Context, streams verb.IO) int {
	const name = "agents codemode --exec"
	var req scriptRequest
	if err := json.NewDecoder(streams.In).Decode(&req); err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("read the request from stdin: %w", err))
	}
	interp, known := scriptInterpreters[cmp.Or(req.Language, "bash")]
	if req.Schema != scriptSchema || !known || strings.TrimSpace(req.Script) == "" {
		return verb.FailRuntime(streams, name, errors.New("want schema 1, language bash|python|javascript and a script"))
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
	return verb.WriteJSONExit(streams, out)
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

func runAgentsCodemode(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents codemode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	exec := fs.Bool("exec", false, "run one script request from stdin and print its result as JSON")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsCodemodeLn))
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
		verb.UsageLine(agentsCodemodeLn)(streams.Err)
		return verb.ExitUsage
	}
	report, err := codemodeState(ctx, want)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "codemode: active=%t  pin=%s  env=%s\n",
		report.Active, cmp.Or(report.Pin, "-"), cmp.Or(report.Env, "-"))
	verb.WriteLine(streams.Out, report.Note)
	return verb.ExitOK
}

// codemodeState writes the pin unless want is status; status tolerates a missing vault and reports no pin.
func codemodeState(ctx context.Context, want string) (codemodeReport, error) {
	report := codemodeReport{Env: os.Getenv(codemodeEnv)}
	store, err := gateway.OpenVaultStore(ctx, "")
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
	report.Active = shellwrap.CodeModeOn(cmp.Or(report.Env, report.Pin))
	if report.Env != "" && report.Pinned && report.Env != report.Pin {
		report.Note = "the CODEMODE environment variable overrides the vault pin in this shell"
	}
	return report, nil
}

func DispatchDir() string { return filepath.Join(paths.StateDir(), "dispatch") }

// WarnSelfRelay emits a report-only warning when an active dispatch relays back to its own agent (R40: never blocks).
func WarnSelfRelay(w io.Writer, agent string) {
	id := strings.TrimSpace(os.Getenv(DispatchIDEnv))
	target := strings.ToLower(strings.TrimSpace(agent))
	if id == "" || target == "" {
		return
	}
	if strings.HasSuffix(strings.ToLower(id), "-"+target) {
		fmt.Fprintf(w, "warning: self-relay detected (%s=%s matches --agent %s)\n", DispatchIDEnv, id, target)
	}
}

// launchBackgroundDispatch forks a detached foreground dispatch with a pre-assigned ID and waits for its record.
func launchBackgroundDispatch(streams verb.IO, preview dispatchPreview, df dispatchFlags) int {
	primary, _ := preview.Plan.Primary()
	id := NewDispatchID(primary.Route.Agent, time.Now())
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	dir := DispatchDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	logPath := filepath.Join(dir, string(id)+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command(exe, buildChildDispatchArgs(df, id, workdir)...)
	cmd.Dir, cmd.Stdin = workdir, strings.NewReader(df.rf.Task)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	waitForDispatchRecord(filepath.Join(dir, string(id)+".json"), bgRecordWait)
	rep := bgDispatchReport{
		ID: id, Agent: primary.Route.Agent, Model: primary.Route.Model,
		Status: "running", PID: pid, LogPath: logPath,
	}
	if df.rf.Format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	fmt.Fprintf(streams.Out, "dispatch: %s  status: running  agent: %s  model: %s  pid: %d\n",
		rep.ID, rep.Agent, rep.Model, rep.PID)
	return verb.ExitOK
}
