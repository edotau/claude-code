package agents

import (
	"cmp"
	"context"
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

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/live"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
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
func settleRunning(rows []dispatchRow, dir string, reaper *tree.Reaper) bool {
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
			takeOverLost(dir, reaper.Reap().Changed)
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
		if !settleRunning(rows, dir, reaper) {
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
			agent = cmp.Or(strings.TrimSpace(r.Dispatch.AgentType), string(r.Dispatch.Route.Agent))
			detail = cmp.Or(r.Note, r.Dispatch.Error, r.Dispatch.Route.DisplayModel())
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
	if name == "agents wait" {
		fs.BoolVar(&a.stream, "stream", false, "stream live events to stderr while waiting (or set CLAUDE_CODE_STREAM=1)")
	}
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
	stream      bool
	ids         []string
}

const agentsWaitLine = "claude-code agents wait [--stream] [--timeout D] [--dir D] [--format text|json] <id>..."

func runAgentsWait(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseDispatchIDs("agents wait", agentsWaitLine, args, streams, 30*time.Minute)
	if code != -1 {
		return code
	}
	var stop func()
	if verb.StreamEnabled(a.stream) {
		stop = startWaitStream(ctx, streams.Err, a.dir, a.ids)
	}
	var rows []dispatchRow
	var ok bool
	if a.dir == DispatchDir() {
		rows, ok = waitViaDaemon(ctx, a.ids, a.timeout)
	}
	if !ok {
		rows = waitDispatches(ctx, a.dir, a.ids, a.timeout)
	}
	if stop != nil {
		stop()
	}
	for _, row := range rows {
		if row.Dispatch != nil && row.Dispatch.Status.Terminal() {
			toldOfEnd(row.Dispatch.ID)
		}
	}
	return renderDispatchRows(streams, rows, a.format, dispatchEndedOK)
}

const agentsCancelLine = "claude-code agents cancel [--timeout D] [--dir D] [--format text|json] <id>..."

// runAgentsCancel signals each live supervisor, trying the daemon first for daemon-owned runs.
func runAgentsCancel(ctx context.Context, args []string, streams verb.IO) int {
	a, code := parseDispatchIDs("agents cancel", agentsCancelLine, args, streams, 10*time.Second)
	if code != -1 {
		return code
	}
	rows := lookupDispatches(tree.NewReader(a.dir).Read(), a.ids)
	var signaled []string
	for i := range rows {
		if releaseHeld(&rows[i]) {
			continue
		}
		if a.dir == DispatchDir() && cancelViaDaemon(ctx, a.timeout, &rows[i]) {
			continue
		}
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

// releaseHeld closes the session an ended --live dispatch still holds open, and reports whether there was one.
func releaseHeld(row *dispatchRow) bool {
	if row.Dispatch == nil || row.Dispatch.Status == status.DispatchRunning {
		return false
	}
	if _, err := SendLiveRequest(filepath.Join(LiveDir(), row.ID+".sock"), live.Request{Close: true}); err != nil {
		return false
	}
	row.Note = "closed the held session"
	return true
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
	toldOfEnd(row.Dispatch.ID)
	out := row.Dispatch.Answer
	if out == "" || row.Dispatch.AnswerTruncated {
		events := dispatchexec.New(*dir, nil, nil).EventsPath(row.Dispatch.ID)
		streamed, err := streamedText(events)
		if err != nil {
			fmt.Fprintf(streams.Err, "claude-code agents result: %v\n", err)
		}
		if streamed != "" {
			out = streamed
		}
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
		d.ID, d.Status, cmp.Or(strings.TrimSpace(d.AgentType), string(d.Route.Agent)), d.Route.DisplayModel(), exposureNote(d.Route)), 120))
	if d.Error != "" {
		verb.WriteLine(streams.Out, textx.WrapIndent(fmt.Sprintf("error (%s): %s", d.ErrorKind, d.Error), 80, 2))
	}
	if d.Plan != nil && len(d.Plan.Hops) > 1 { // a relay's hand-back is this text, so the tries must be in it
		for _, h := range d.Plan.Hops {
			fmt.Fprintf(streams.Out, "  try %d: %s·%s %s: %s\n", h.N, h.Route.Provider, h.Route.Profile, h.Route.DisplayModel(), h.Reason)
		}
	}
	verb.WriteLine(streams.Out, res.Output)
	return code
}

func DispatchDir() string { return filepath.Join(paths.StateDir(), "dispatch") }

// ChildEnv is this process's environment for a dispatch it starts; the child's record, not the env, holds its depth.
func ChildEnv(id ids.DispatchID) []string {
	return append(os.Environ(), DispatchIDEnv+"="+string(id))
}

// Nest places t one depth and level under its parent's record (this process's dispatch when unset), else at a root.
func Nest(t subagents.Trace) subagents.Trace {
	t.Parent = cmp.Or(t.Parent, ids.DispatchID(strings.TrimSpace(os.Getenv(DispatchIDEnv))))
	envOwner := ids.TaskRef(strings.TrimSpace(os.Getenv(subagents.OwnerEnv)))
	if t.Parent != "" {
		if p, err := readDispatchFile(DispatchDir(), t.Parent); err == nil {
			t.Owner = cmp.Or(t.Owner, p.Trace.Owner)
			c := p.Trace.Child(t.Dispatch)
			t.Root, t.Depth, t.Level = c.Root, max(c.Depth, 2), c.Level
			return t
		}
	}
	if t.Owner == "" && envOwner.IsValid() {
		t.Owner = envOwner
	}
	t.Root, t.Depth, t.Level = cmp.Or(t.Root, t.Dispatch), 1, 0
	return t
}

// CapDepth runs a dispatch past agent_pools max_depth or its sub-tree's max_levels as a leaf: fan_out is not applied.
func CapDepth(ctx context.Context, plans []subagents.AbilityPlan, t subagents.Trace, errw io.Writer) []subagents.AbilityPlan {
	if t.Depth <= 1 && t.Level <= 1 {
		return plans
	}
	topo, err := gateway.PoolTopologyFor(ctx, "", "")
	if err != nil || topo == nil {
		return plans
	}
	var why string
	switch {
	case t.Depth > topo.EffectiveMaxDepth():
		why = fmt.Sprintf("dispatch depth %d is past agent_pools max_depth %d", t.Depth, topo.EffectiveMaxDepth())
	case t.Level > topo.EffectiveMaxLevels():
		why = fmt.Sprintf("sub-tree level %d is past agent_pools max_levels %d", t.Level, topo.EffectiveMaxLevels())
	default:
		return plans
	}
	fmt.Fprintf(errw, "claude-code agents dispatch: %s; it runs as a leaf\n", why)
	out := slices.Clone(plans)
	for i := range out {
		if out[i].Ability == subagents.AbilityFanOut && out[i].Applied {
			out[i].Applied, out[i].Reason = false, why
		}
	}
	return out
}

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

// launchBackgroundDispatch hands off to the running proxy daemon when available, else forks a detached child.
func launchBackgroundDispatch(streams verb.IO, preview dispatchPreview, df dispatchFlags) int {
	primary, _ := preview.Plan.Primary()
	if df.rf.Profile == "" && primary.Route.Profile != "" {
		df.rf.Profile = string(primary.Route.Profile)
		df.rf.Provider = cmp.Or(df.rf.Provider, string(primary.Route.Provider))
		if primary.Route.Login.Valid() {
			gateway.HoldLoginSlot(primary.Route.Login)() // advance LRU rotation before returning to concurrent callers
		}
	}
	id := NewDispatchID(primary.Route.Agent, time.Now())
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	childArgs := buildChildDispatchArgs(df, id, workdir)
	if rep, ok := launchViaDaemon(id, primary, workdir, df, childArgs); ok {
		return writeBGReport(streams, rep, df.rf.Format)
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
	cmd := exec.Command(exe, childArgs...)
	cmd.Dir, cmd.Stdin = workdir, strings.NewReader(df.rf.Task)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	waitForDispatchRecord(filepath.Join(dir, string(id)+".json"), bgRecordWait)
	rep := bgDispatchReport{
		ID: id, Agent: primary.Route.Agent, AgentType: cmp.Or(strings.TrimSpace(df.agentType), string(primary.Route.Agent)),
		Model: route.ModelID(primary.Route.DisplayModel()), Status: "running", PID: pid, LogPath: logPath,
	}
	return writeBGReport(streams, rep, df.rf.Format)
}

func writeBGReport(streams verb.IO, rep bgDispatchReport, format string) int {
	if format == "json" {
		return verb.WriteJSONExit(streams, rep)
	}
	mode := ""
	if rep.Detached {
		mode = "  owner: daemon"
	}
	fmt.Fprintf(streams.Out, "dispatch: %s  status: %s  agent: %s  model: %s  pid: %d%s\n",
		rep.ID, rep.Status, cmp.Or(strings.TrimSpace(rep.AgentType), string(rep.Agent)), rep.Model, rep.PID, mode)
	return verb.ExitOK
}
