package tree

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/contract"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/inflight"
	"github.com/edotau/claude-code/internal/routing/route"
)

// runningDispatches lists active dispatch jobs machine-wide (running first, then unreaped lost), newest first.
func runningDispatches(now time.Time) []Dispatch {
	var live, lost []Dispatch
	recs, _ := agent.RunningRecent(agent.AllRecords)
	for _, rec := range recs {
		disp := dispatchFromRecord(rec, "", now)
		disp.Repo = rec.Repo
		disp.sessionID, disp.cwd, disp.started, disp.prompt = rec.SessionID, cmp.Or(rec.Request.WorkDir, rec.Repo), rec.Time, rec.Request.Prompt
		if disp.Status == statusLost {
			lost = append(lost, disp)
		} else {
			live = append(live, disp)
		}
	}
	return append(live, lost...)
}

// dropDispatchSessions returns sessions minus bare rows that duplicate a running headless claude dispatch.
func dropDispatchSessions(sessions []Session, dispatches []Dispatch) []Session {
	out := make([]Session, 0, len(sessions))
	for _, s := range sessions {
		if len(s.Subagents) == 0 && len(s.Workflows) == 0 && len(s.Dispatches) == 0 && matchesClaudeDispatch(s, dispatches) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// matchesClaudeDispatch reports whether s is the session a live claude dispatch spawned (by id, else by cwd+time).
func matchesClaudeDispatch(s Session, dispatches []Dispatch) bool {
	for _, l := range dispatches {
		if l.Status == statusLost {
			continue
		}
		if s, ok := agent.LookupSchema(l.Agent); !ok || s.External() {
			continue
		}
		if l.sessionID != "" { // a known id decides alone: a title match must not claim another session
			if l.sessionID == s.ID {
				return true
			}
			continue
		}
		if matchesDispatchTitle(s, l) {
			return true
		}
	}
	return false
}

func matchesDispatchTitle(s Session, l Dispatch) bool {
	return l.cwd != "" && l.cwd == s.Cwd && !s.Updated.Before(l.started) && s.Title != "" &&
		strings.HasPrefix(textutil.OneLine(strings.TrimSpace(l.prompt)), strings.TrimSuffix(s.Title, "…"))
}

const reapStampFile = ".reap.stamp"

var reapCooldown = 30 * time.Second

// reapDue gates silent background reaps behind a stamp file so short-lived CLI calls exit without scanning.
func reapDue(dir string) bool {
	stamp := filepath.Join(dir, reapStampFile)
	if reapCooldown > 0 {
		if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < reapCooldown {
			return false
		}
	}
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(stamp, nil, 0o600)
	return true
}

// Reap errors out lost running dispatches, removes dead inflight markers, stops orphaned children; dryRun only prints.
func Reap(dryRun bool, out, errw io.Writer) int {
	if !dryRun && out == io.Discard && !reapDue(paths.DispatchDir()) {
		return 0
	}
	verb := "reaped"
	if dryRun {
		verb = "would reap"
	}
	snapshot, err := agent.RunningRecent(agent.AllRecords)
	if err != nil {
		fmt.Fprintln(errw, "agents cancel --lost:", err)
		return 1
	}
	records, code := reapRecords(snapshot, dryRun, verb, out, errw)
	socks, sockCode := reapSockets(dryRun, verb, out, errw)
	markers, err := reapMarkers(dryRun, verb, out)
	if err != nil {
		fmt.Fprintln(errw, "agents cancel --lost:", err)
		code = 1
	}
	orphans, orphanCode := reapOrphans(dryRun, verb, out, errw)
	contracts, contractCode := reapContracts(dryRun, out, errw)
	if !dryRun {
		agent.ReconcileActive(paths.DispatchDir())
	}
	code = max(code, sockCode, orphanCode, contractCode)
	if records+markers+socks+orphans+contracts == 0 {
		fmt.Fprintln(out, "agents cancel --lost: nothing to reap")
		return code
	}
	fmt.Fprintf(out, "%s %d dispatches, %d markers, %d sockets, %d orphans\n", verb, records, markers, socks, orphans)
	return code
}

// ContractEnv wires contract.Reap to the dispatch records; Successor re-sends a lost holder's dispatch once.
func ContractEnv() contract.Env {
	return contract.Env{Lost: holderLost, Successor: resendHolder, Claimed: agent.ResendClaimed}
}

// resend is agent.Resend; tests swap it.
var resend = agent.Resend

// resendHolder is the new dispatch of c's lost holder, "" when it cannot be re-sent (c is then failed owner-dead).
func resendHolder(c contract.Contract) string {
	holder := c.Holders[len(c.Holders)-1]
	if rec, err := agent.LoadRecord(holder); err == nil {
		if rec.Status == wire.StatusOK {
			return "" // it finished: only its settle failed, and a re-run would repeat its edits
		}
		if rec.NoResend(time.Now()) {
			return "" // a user cancel or a budget end (lost past its own deadline) is not a lost process (A4)
		}
	}
	next, err := resend(context.Background(), holder)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reap: contract %s: re-send: %v\n", c.ID, err)
		return ""
	}
	return next
}

// holderLost: the holder's record is pruned, or no longer running while its contract is working (owner gone unsettled).
func holderLost(id string) bool {
	rec, err := agent.LoadRecord(id)
	if err != nil {
		return errors.Is(err, agent.ErrNoRecord)
	}
	return rec.Status != "running" || !rec.Alive()
}

// reapContracts fails or re-assigns the contracts of lost owners; a dry run only lists them.
func reapContracts(dryRun bool, out, errw io.Writer) (int, int) {
	if dryRun {
		orphans, err := contract.Orphans(ContractEnv())
		for _, c := range orphans {
			fmt.Fprintf(out, "would reap contract %s (holder %s lost)\n", c.ID, c.Holders[len(c.Holders)-1])
		}
		if err != nil {
			fmt.Fprintln(errw, "agents cancel --lost: contracts:", err)
			return len(orphans), 1
		}
		return len(orphans), 0
	}
	done, err := contract.Reap(ContractEnv())
	for _, r := range done {
		fmt.Fprintf(out, "reaped contract %s %s (holder %s lost)\n", r.ID, r.Action, r.Holder)
	}
	if err != nil {
		fmt.Fprintln(errw, "agents cancel --lost: contracts:", err)
		return len(done), 1
	}
	return len(done), 0
}

const percent = 100

// contractNote is the one-line state of the contract id owns, "" when it owns none.
func contractNote(id string) string {
	c, err := contract.Load(id)
	if err != nil {
		return ""
	}
	spent := wire.SpentBy(c)
	parts := []string{"contract " + string(c.State()), "owner " + c.Owner.Agent,
		fmt.Sprintf("leaves %d/%d", spent.Leaves, c.Limits.Leaves)}
	if c.Scope.Lane != "" {
		parts = append(parts, "lane "+c.Scope.Lane)
	}
	if spent.Tokens > 0 && c.Limits.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d%% budget", spent.Tokens*percent/c.Limits.Tokens))
	}
	if un := c.Unmet(); len(un) > 0 {
		parts = append(parts, "unmet "+strings.Join(termNames(un), ","))
	}
	return "[" + strings.Join(parts, " · ") + "]"
}

func termNames(ts []contract.Term) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = string(t)
	}
	return out
}

func reapRecords(snapshot []agent.Record, dryRun bool, verb string, out, errw io.Writer) (int, int) {
	code, records := 0, 0
	for _, rec := range snapshot {
		if rec.Status != "running" || rec.Alive() {
			continue
		}
		cur, err := agent.LoadRecord(rec.ID)
		if err != nil || cur.Status != "running" || cur.Alive() {
			continue // the owner may have finished or started after the snapshot
		}
		outcome := ""
		settle := func(r agent.Record) agent.Record {
			r, outcome = settleDead(r)
			return r
		}
		if dryRun {
			rec, outcome = settleDead(cur)
		} else {
			var repaired bool
			if rec, repaired, err = agent.RepairDead(cur.ID, settle); err != nil {
				fmt.Fprintf(errw, "agents cancel --lost: %s: %v\n", cur.ID, err)
				code = 1
				continue
			}
			if !repaired {
				continue // the owner revived or finished it while we waited for the lock
			}
		}
		fmt.Fprintf(out, "%s %s %s (%s, pid %d)\n", verb, outcome, rec.ID, rec.Agent, rec.PID)
		records++
	}
	return records, code
}

// settleDead finishes a dead record from its saved result, else marks it error; what the run saved is kept.
func settleDead(cur agent.Record) (agent.Record, string) {
	env, ok := cur.SavedEnvelope()
	if ok && env.Status == wire.StatusOK && env.Error == nil && (env.Answer != "" || len(env.Structured) > 0) {
		cur.Finish(envelopeResult(env), nil, time.Duration(env.DurationMs)*time.Millisecond)
		return cur, "finished dispatch (result saved before the process left)"
	}
	if ok {
		cur = keepSaved(cur, env)
	}
	cur.Status = "error"
	if cur.Error == "" {
		cur.Error = agent.LostError + cur.LostProcessDetail()
	}
	if cur.SettleLostPastDeadline(reapNow()) {
		return cur, "dispatch (" + cur.BudgetKind + " budget end)"
	}
	return cur, "dispatch"
}

// keepSaved fills cur's unset error, usage, duration and budget end from the envelope the run saved.
func keepSaved(cur agent.Record, env wire.Envelope) agent.Record {
	if cur.BudgetKind == "" && env.BudgetKind != "" {
		cur.BudgetKind, cur.StoppedAt, cur.Changed = env.BudgetKind, env.StoppedAt, env.Changed
	}
	if env.Error != nil && cur.Error == "" {
		cur.Error = textutil.RedactSecrets(env.Error.Message)
	}
	if cur.Usage == nil && env.Usage != nil {
		cur.Usage = env.Usage
	}
	if cur.DurationMs == 0 {
		cur.DurationMs = env.DurationMs
	}
	return cur
}

// envelopeResult is the part of env that Record.Finish reads back.
func envelopeResult(env wire.Envelope) wire.Result {
	res := wire.Result{Agent: env.Agent, Provider: env.Provider, Model: env.Model, Invoked: env.Invoked,
		SessionID: env.SessionID, FallbackReason: env.FallbackReason, Type: env.Type, Runner: env.Runner}
	if env.Runner != "" { // the envelope's agent is the asked one; the runner is who executed
		res.Agent, res.Asked = env.Runner, env.Agent
	}
	if env.Fallback != nil {
		res.Fallback = *env.Fallback
	}
	return res
}

// reapSockets removes sockets whose holder is dead or has no dispatch record; returns the count, 1 on a failed remove.
func reapSockets(dryRun bool, verb string, out, errw io.Writer) (int, int) {
	socks, _ := filepath.Glob(filepath.Join(paths.DispatchDir(), "*"+wire.LiveSockSuffix))
	n, code := 0, 0
	for _, sock := range socks {
		id := strings.TrimSuffix(filepath.Base(sock), wire.LiveSockSuffix)
		if socketHolderAlive(id) {
			continue
		}
		if !dryRun {
			if err := os.Remove(sock); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					fmt.Fprintf(errw, "agents cancel --lost: socket %s: %v\n", filepath.Base(sock), err)
					code = 1
				}
				continue
			}
		}
		fmt.Fprintf(out, "%s socket %s\n", verb, filepath.Base(sock))
		n++
	}
	return n, code
}

// Seams for tests: the process table, the group signal, the clock and the SIGTERM-to-SIGKILL wait.
var (
	listProcs   = proc.List
	signalGroup = proc.SignalGroup
	reapNow     = time.Now
	reapSleep   = time.Sleep
)

// orphanGrace is how long a SIGTERMed orphan gets before its group is killed.
const orphanGrace = 3 * time.Second

// orphanSlack is how far past its dispatch deadline a child may run before it counts as leaked.
const orphanSlack = time.Minute

// Missing records have no timeout bound, so confirmed orphans need a fixed reclamation ceiling.
var orphanMissingTimeout = 24 * time.Hour

// reapOrphans stops the children orphanedChildren finds; returns their count and 1 on a failed signal or listing.
func reapOrphans(dryRun bool, verb string, out, errw io.Writer) (int, int) {
	procs, err := listProcs(proc.DispatchIDEnv)
	if err != nil {
		fmt.Fprintf(errw, "agents cancel --lost: process table: %v\n", err)
		return 0, 1
	}
	now := reapNow()
	n, code := 0, 0
	for _, o := range orphanedChildren(procs, now) {
		if !dryRun {
			if err := stopGroup(o.PID); err != nil {
				fmt.Fprintf(errw, "agents cancel --lost: orphan pid %d: %v\n", o.PID, err)
				code = 1
				continue
			}
		}
		fmt.Fprintf(out, "%s orphan %s pid %d (dispatch %s, up %s)\n", verb, o.Exe, o.PID, o.Mark,
			now.Sub(o.Start).Round(time.Second))
		n++
	}
	return n, code
}

// orphanedChildren picks marked, group-leading dispatch children whose dispatcher is gone and past the deadline.
func orphanedChildren(procs []proc.Info, now time.Time) []proc.Info {
	byPID := make(map[int]proc.Info, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	var out []proc.Info
	for _, p := range procs {
		if p.Mark == "" || p.PGID != p.PID || !parentGone(p, byPID) {
			continue
		}
		deadline, ok := orphanDeadline(p.Mark)
		if ok && now.Sub(p.Start) > deadline+orphanSlack {
			out = append(out, p)
		}
	}
	return out
}

// parentGone reports whether p's parent is init or a subreaper (it was reparented) or no longer exists.
func parentGone(p proc.Info, byPID map[int]proc.Info) bool {
	parent, found := byPID[p.PPID]
	return p.PPID <= 1 || !found || slices.Contains([]string{"init", "systemd", "launchd"}, parent.Exe)
}

// orphanDeadline is the longest a child of dispatch id may run (its attempt timeout); false while it is alive.
func orphanDeadline(id string) (time.Duration, bool) {
	rec, err := agent.LoadRecord(id)
	switch {
	case err != nil: // a pruned record may have allowed a longer timeout
		return orphanMissingTimeout, true
	case rec.Alive():
		return 0, false
	}
	return agent.AttemptTimeoutFor(rec.Request), true
}

// stopGroup sends pid's process group SIGTERM, then SIGKILL after orphanGrace if the leader or a member is still there.
func stopGroup(pid int) error {
	if pid == os.Getpid() { // never our own group
		return fmt.Errorf("refusing to signal our own group %d", pid)
	}
	if err := signalGroup(pid, syscall.SIGTERM); err != nil {
		return err
	}
	reapSleep(orphanGrace)
	if !pidAlive(pid) && !groupHasMembers(pid) {
		return nil
	}
	return signalGroup(pid, syscall.SIGKILL)
}

// groupHasMembers reports a live process in group pgid; an unreadable table says yes, so the group is still killed.
func groupHasMembers(pgid int) bool {
	procs, err := listProcs(proc.DispatchIDEnv)
	return err != nil || slices.ContainsFunc(procs, func(p proc.Info) bool { return p.PGID == pgid })
}

// socketHolderAlive reads id's record at call time, so a session started during the reap keeps its socket.
func socketHolderAlive(id string) bool {
	rec, err := agent.LoadRecord(id)
	return err == nil && rec.Alive()
}

// reapMarkers prints the markers inflight.Sweep removed (or would remove) and returns their count.
func reapMarkers(dryRun bool, verb string, out io.Writer) (int, error) {
	removed, err := inflight.Sweep(dryRun)
	for _, name := range removed {
		fmt.Fprintf(out, "%s marker %s\n", verb, name)
	}
	return len(removed), err
}

// pendingAskMarker flags a Bash arg as a relay that launched `ask` and has not seen its exit line yet.
const pendingAskMarker = "ask --agent"

// firstTimestamp reads a transcript first record timestamp: the subagent start time, zero on failure.
func firstTimestamp(path string) time.Time {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	sc := newLineScanner(f)
	if sc.Scan() {
		var rec struct {
			Timestamp string `json:"timestamp"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil {
			return parseRFC3339(rec.Timestamp)
		}
	}
	return time.Time{}
}

// dispatchFromRecord renders a dispatch record; a still-running record reports its elapsed time so far.
func dispatchFromRecord(rec agent.Record, matched string, now time.Time) Dispatch {
	d := dispatchBase(rec, matched, now)
	d.Task = strings.TrimSpace(contractNote(rec.ID) + " " + d.Task)
	return applySignal(d, rec, now)
}

// dispatchBase is dispatchFromRecord before the contract note and the running-state signals, which change over time.
func dispatchBase(rec agent.Record, matched string, now time.Time) Dispatch {
	duration := rec.Elapsed()
	if duration == "" && rec.Status == "running" {
		duration = now.Sub(rec.Time).Round(time.Second).String()
	}
	task, _, _ := strings.Cut(briefTask(rec.Request.Prompt), "\n")
	usage := rec.Usage
	if usage == nil && rec.Activity != nil && rec.Activity.Usage != (wire.Usage{}) {
		live := rec.Activity.Usage // a running record has only the 2 s activity snapshot
		usage = &live
	}
	status := rec.Status
	if status == "error" && rec.FailKind == agent.FailCancelled {
		status = "cancelled"
	}
	return Dispatch{
		ID: rec.ID, Agent: rec.Agent, Provider: rec.Provider, Model: cmp.Or(rec.Model, rec.Request.Model),
		Status: status, Duration: duration, Started: rec.Time.UTC(), Fallback: rec.Fallback, Runner: agent.RunnerOf(rec), recType: rec.Type,
		FallbackReason: rec.FallbackReason, Matched: matched, Repo: rec.Repo, Route: route.Join(rec.Route.Provider, rec.Route.Profile), Task: task, Proxy: rec.Proxy, Log: rec.LogPath(),
		Parent: rec.Parent, Depth: rec.Depth, Usage: usage, cwd: cmp.Or(rec.Request.WorkDir, rec.Repo),
		carry: rec.Request.Carry, codeMode: answeredInCodeMode(rec), routeKind: cmp.Or(rec.RanRoute.Provider, rec.Route.Provider), takeover: rec.TakeoverOf != "", launch: launchLabel(rec),
	}
}

// answeredInCodeMode: the record asked pi for codemode and pi (not a fallback agent) answered.
func answeredInCodeMode(rec agent.Record) bool {
	return (rec.Request.Codemode == "on" || rec.Request.Codemode == "only") && cmp.Or(rec.RanAs, rec.Agent) == agentid.Pi
}

// buildDispatches returns each "ask: dispatch <id>" the transcript shows, plus a heuristic match when `ask` is pending.
func buildDispatches(transcriptPath, cwd string, now time.Time, act Activity, recs []agent.Record) []Dispatch {
	var dispatches []Dispatch
	matched := map[string]bool{}
	for _, rec := range recs {
		dispatches = append(dispatches, dispatchFromRecord(rec, "", now))
		matched[rec.ID] = true
	}
	if act.Tool == "Bash" && strings.Contains(act.Arg, pendingAskMarker) {
		if disp := pendingDispatch(transcriptPath, cwd, matched, act.At, now); disp != nil {
			dispatches = append(dispatches, *disp)
		}
	}
	return dispatches
}

// askLaunchWindow is how long after its `ask` tool_use a relay's own dispatch may start; a later one is another leaf's.
const askLaunchWindow = 2 * time.Minute

// pendingDispatch is the newest running dispatch in cwd started after the subagent and within askLaunchWindow of asked.
func pendingDispatch(transcriptPath, cwd string, matched map[string]bool, asked, now time.Time) *Dispatch {
	start := firstTimestamp(transcriptPath)
	for _, rec := range agent.RecentRecords(50) {
		if matched[rec.ID] || rec.Status != "running" || rec.Request.WorkDir != cwd {
			continue
		}
		if !start.IsZero() && rec.Time.Before(start) || !asked.IsZero() && rec.Time.After(asked.Add(askLaunchWindow)) {
			continue
		}
		disp := dispatchFromRecord(rec, "heuristic", now)
		return &disp
	}
	return nil
}

// quietAfter is how long a running dispatch may go without an event or log write before its row reads "quiet".
var quietAfter = 5 * time.Minute

// applySignal stamps a running dispatch with its last sign of life and whether that is older than quietAfter.
func applySignal(d Dispatch, rec agent.Record, now time.Time) Dispatch {
	if rec.Status != statusRunning {
		return d
	}
	if !rec.Alive() {
		d.Status = "lost"
		return d
	}
	d.LastSignal, d.SignalSource = agent.LastSignal(rec)
	d.Quiet = now.Sub(d.LastSignal) > quietAfter
	d.Live = agent.ProgressOf(rec, now).Fragment(80)
	return d
}
