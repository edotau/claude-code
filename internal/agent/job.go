// job.go is background-job control on top of the dispatch log (claude-code agents dispatch --job).

package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/agent/pack"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/contract"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/route"
)

// RepoRoot is the main checkout root for cwd, falling back to cwd when git fails.
func RepoRoot(ctx context.Context, cwd string) string {
	_, repo := treeAndRepo(ctx, cwd)
	return repo
}

// WritableRoots is where a tools dispatch may write besides its cwd: the harness, its lanes and cwd's repo.
func WritableRoots(cwd string) []string {
	harness := paths.Real(paths.ConfigDir())
	cand := []string{harness, paths.LaneRoot(harness)}
	if cwd != "" {
		cand = append(cand, paths.Real(RepoRoot(context.Background(), cwd)))
	}
	var roots []string // only existing dirs: agy's --add-dir fails every command on a missing one
	for _, d := range cand {
		if fi, err := os.Stat(d); d != "" && err == nil && fi.IsDir() && !slices.Contains(roots, d) {
			roots = append(roots, d)
		}
	}
	return roots
}

// treeAndRepo is cwd's git top (the working tree) and its main checkout root; "" and cwd when git fails.
func treeAndRepo(ctx context.Context, cwd string) (tree, repo string) {
	top := paths.GitTop(ctx, cwd)
	if top == "" {
		return "", cwd
	}
	return top, paths.MainCheckout(top)
}

type treeKey struct{}

// lookupTreeAndRepo and collectPackSpec are package seams so tests can count batch prep cache hits.
var (
	lookupTreeAndRepo = treeAndRepo
	collectPackSpec   = pack.CollectSpec
)

type batchPrepKey struct{}

type treeSlot struct {
	once sync.Once
	tree string
	repo string
}

type packSlot struct {
	once sync.Once
	ctx  pack.Context
	err  error
}

type batchPrep struct {
	mu    sync.Mutex
	trees map[string]*treeSlot
	packs map[string]*packSlot
}

// WithBatchPrep attaches a concurrency-safe cache for immutable batch preparation (git root and pack collection).
func WithBatchPrep(ctx context.Context) context.Context {
	if ctx != nil {
		if _, ok := ctx.Value(batchPrepKey{}).(*batchPrep); ok {
			return ctx
		}
	}
	return context.WithValue(ctx, batchPrepKey{}, &batchPrep{
		trees: map[string]*treeSlot{},
		packs: map[string]*packSlot{},
	})
}

func batchPrepOf(ctx context.Context) *batchPrep {
	if ctx == nil {
		return nil
	}
	bp, _ := ctx.Value(batchPrepKey{}).(*batchPrep)
	return bp
}

func (b *batchPrep) tree(ctx context.Context, cwd string) (string, string) {
	b.mu.Lock()
	slot := b.trees[cwd]
	if slot == nil {
		slot = &treeSlot{}
		b.trees[cwd] = slot
	}
	b.mu.Unlock()
	slot.once.Do(func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		slot.tree, slot.repo = lookupTreeAndRepo(tctx, cwd)
	})
	return slot.tree, slot.repo
}

func (b *batchPrep) collect(ctx context.Context, s pack.Spec, cwd string, budget int) (pack.Context, error) {
	raw, _ := json.Marshal(struct {
		CWD    string    `json:"cwd"`
		Budget int       `json:"budget"`
		Spec   pack.Spec `json:"spec"`
	}{CWD: cwd, Budget: budget, Spec: s})
	key := string(raw)
	b.mu.Lock()
	slot := b.packs[key]
	if slot == nil {
		slot = &packSlot{}
		b.packs[key] = slot
	}
	b.mu.Unlock()
	slot.once.Do(func() {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		slot.ctx, slot.err = collectPackSpec(pctx, s, cwd, budget)
	})
	return slot.ctx, slot.err
}

func batchPackBuild(ctx context.Context, s pack.Spec, task, cwd string, budget int) (pack.Packed, error) {
	if bp := batchPrepOf(ctx); bp != nil {
		collected, err := bp.collect(ctx, s, cwd, budget)
		if err != nil {
			return pack.Packed{}, err
		}
		return pack.BuildFrom(s, task, collected, budget)
	}
	return pack.Build(ctx, s, task, cwd, budget)
}

// startTreeAndRepo runs treeAndRepo for workdir ("" is the process cwd) in the background; the func joins it.
func startTreeAndRepo(ctx context.Context, workdir string) func() (string, string) {
	done := make(chan [2]string, 1)
	go func() {
		cwd := workdir
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		var t, r string
		if bp := batchPrepOf(ctx); bp != nil {
			t, r = bp.tree(ctx, cwd)
		} else {
			t, r = lookupTreeAndRepo(ctx, cwd)
		}
		done <- [2]string{t, r}
	}()
	return sync.OnceValues(func() (string, string) { p := <-done; return p[0], p[1] })
}

// executable is swapped by tests.
var executable = os.Executable

// spawnStub, when set, receives the detached child's argv, built environment and opened log path, not a process.
var spawnStub func(argv, env []string, logPath string) error

// StubSpawnForTest hands the detached child's argv, environment and log path to fn, for other packages' tests.
func StubSpawnForTest(fn func(argv, env []string, logPath string) error) (restore func()) {
	old := spawnStub
	spawnStub = fn
	return func() { spawnStub = old }
}

func openJobLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_TRUNC, 0o600)
}

// stubSpawn opens the job log like a real spawn, hands the child to the stub and marks rec background on success.
func stubSpawn(rec *Record, argv, env []string, logPath string) error {
	logFile, err := openJobLog(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	if err := spawnStub(argv, env, logPath); err != nil {
		return err
	}
	rec.Background = true
	return nil
}

// SpawnContext re-execs claude-code detached on rec; it never saves, as a post-Start save could clobber a fast child.
func SpawnContext(ctx context.Context, rec *Record, extra []string) error {
	return SpawnArgvContext(ctx, rec, append([]string{"agents", "dispatch", "--job", rec.ID}, extra...), nil)
}

// SpawnArgvContext preserves run values while detaching the child lifetime.
func SpawnArgvContext(ctx context.Context, rec *Record, argv, env []string) error {
	ctx, _ = RunValues(ctx, nil)
	parent, _ := ctx.Value(dispatchIDKey{}).(string)
	ctx = withDispatchID(ctx, rec.ID, rec.Depth)
	if parent != "" { // the job inherits the parent's chosen proxy, keyed by its own id only while its env is built
		routeMu.Lock()
		if label, ok := chosenByID[parent]; ok {
			chosenByID[rec.ID] = label
		}
		routeMu.Unlock()
		defer forgetChosenProxy(ctx)
	}
	childEnv := func() []string { return (EnvSpec{Mode: EnvClaude, Extra: env}).Environ(context.WithoutCancel(ctx)) }
	logPath := rec.LogPath()
	if spawnStub != nil {
		return stubSpawn(rec, argv, childEnv(), logPath)
	}
	exe, err := executable()
	if err != nil {
		return err
	}
	if proc.IsSelfUnderTest(exe) {
		return errors.New("agent: refusing to relaunch the test binary as a job")
	}
	logFile, err := openJobLog(logPath)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.CommandContext(context.Background(), exe, argv...) // detached child must outlive this process, not any caller ctx
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.Env = childEnv()
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}

	rec.PID, rec.Log, rec.Background = cmd.Process.Pid, logPath, true
	rec.PIDStart, _ = proc.StartTime(rec.PID) // "" on failure: Cancel then refuses to signal this pid
	// persist the pid while the on-disk one is 0, so a child dying before ClaimJob is not alive and cancel has a pid
	_ = NotePID(*rec, false)
	stopJev(rec.ID)                // the detached child starts its own shadow; this process never takes the one it prepared
	go func() { _ = cmd.Wait() }() // reap the detached child; its exit status is read from the record, not here
	return nil
}

// list is name's dispatch records, newest first; a ref decodes only the files it prefixes, else !all keeps Repo.
func list(ctx context.Context, name, cwd, ref string, all bool) []Record {
	repo := ""
	if ref == "" && !all {
		repo = RepoRoot(ctx, cwd)
	}
	var out []Record
	names, _ := recordNames(paths.DispatchDir())
	for _, n := range slices.Backward(names) {
		if !strings.HasPrefix(n, ref) {
			continue
		}
		if r, err := readRecord(filepath.Join(paths.DispatchDir(), n)); err == nil && r.Agent == name && (ref != "" || all || r.Repo == repo) {
			out = append(out, reapLost(r))
		}
	}
	return out
}

// resolveRecord picks by exact id, unique id prefix, else the newest record matching pred.
func resolveRecord(recs []Record, ref string, pred func(Record) bool) (Record, error) {
	if ref != "" {
		var match []Record
		for _, r := range recs {
			if r.ID == ref {
				return r, nil
			}
			if strings.HasPrefix(r.ID, ref) {
				match = append(match, r)
			}
		}
		switch len(match) {
		case 1:
			return match[0], nil
		case 0:
			return Record{}, fmt.Errorf("no dispatch matches %q (see claude-code agents status)", ref)
		default:
			return Record{}, fmt.Errorf("%q matches %d dispatches, be more specific (see claude-code agents status)", ref, len(match))
		}
	}
	for _, r := range recs {
		if pred == nil || pred(r) {
			return r, nil
		}
	}
	return Record{}, errors.New("no matching dispatch found (see claude-code agents status)")
}

// jobArgvSettled reads rec's pid argv, retrying ~500ms: a forked, not yet exec'd child shows the parent's /proc argv.
func jobArgvSettled(rec *Record) ([]string, error) {
	var argv []string
	var err error
	for i := range 5 {
		if argv, err = proc.Argv(rec.PID); err != nil || isOwnArgv(argv, rec) {
			return argv, err
		}
		if i < 4 {
			time.Sleep(pollStep)
		}
	}
	return argv, nil
}

// isOwnArgv reports whether argv is rec's detached job: a `dispatch|ask --job <id>` child or a split review child.
func isOwnArgv(argv []string, rec *Record) bool {
	return isJobArgv(argv, rec.ID) || isReviewArgv(argv, rec)
}

// isJobArgv accepts both dispatch and legacy ask jobs until Phase 4.1; --job and id must be whole arguments.
func isJobArgv(argv []string, id string) bool {
	verb := slices.Contains(argv, "dispatch") || slices.Contains(argv, "ask")
	return verb && slices.Contains(argv, "--job") && slices.Contains(argv, id)
}

// isReviewArgv reports whether argv is rec's split review: `<agent> review` at argv[1], or [2] under an interpreter.
func isReviewArgv(argv []string, rec *Record) bool {
	if rec.Progress == "" {
		return false
	}
	for _, i := range []int{1, 2} {
		if i+1 < len(argv) && argv[i] == rec.Agent && argv[i+1] == "review" {
			return true
		}
	}
	return false
}

func failIfRunning(rec *Record, msg string, deadOnly bool) (bool, error) {
	kind := FailAvailability // a dead process says nothing about the model
	if !deadOnly {
		kind = FailCancelled // the user's cancel stays cancelled whatever signal ended the process
	}
	fix := func(r Record) Record {
		r.Status, r.FailKind = "error", kind
		if r.Error == "" {
			r.Error = msg
		}
		return r
	}
	update := UpdateRunning
	if deadOnly {
		update = RepairDead
	}
	cur, applied, err := update(rec.ID, fix)
	if err != nil {
		return false, err
	}
	*rec = cur
	return applied, nil
}

// Cancel checks rec.PID is still its job, SIGINTs it (SIGKILL after 5s), then marks a still-running record cancelled.
func Cancel(rec *Record) error {
	_, err := cancel(rec)
	return err
}

// cancel reports false when the job settled its own record before this cancel could end it.
func cancel(rec *Record) (bool, error) {
	if rec.PID <= 0 {
		return false, fmt.Errorf("dispatch %q has no pid to cancel", rec.ID)
	}
	if !proc.Alive(rec.PID) {
		return failIfRunning(rec, "process gone", true)
	}
	token, err := MarkCancelling(rec.ID) // before the signal: a watchdog seeing the dead pid must find it cancelled
	if err != nil {
		return false, err
	}
	if settledAlready(rec) { // nothing was signalled: drop the marker so the finished record carries no cancel
		_ = ClearCancelling(rec.ID, token)
		return false, nil
	}
	if err := stopJob(rec); err != nil {
		if errors.Is(err, errNotSignalled) { // once signalled the cancel stays: the job may be dying
			_ = ClearCancelling(rec.ID, token)
		}
		return false, err
	}
	return finishCancel(rec, token)
}

// finishCancel ends a signalled job as cancelled; an end the job wrote after the signal counts unless it is ok.
func finishCancel(rec *Record, token string) (bool, error) {
	applied, err := failIfRunning(rec, "cancelled by claude-code agents cancel", false)
	if err != nil {
		return false, err
	}
	if !applied && rec.Status == "ok" { // the job finished successfully: it carries no cancel marker
		_ = ClearCancelling(rec.ID, token)
		return false, nil
	}
	if err := failHeldContract(rec.ID); err != nil { // the killed process cannot settle it: no holder stays working
		return false, err
	}
	return true, nil
}

// settledAlready reports a job that ended before any signal, leaving rec as it ended.
func settledAlready(rec *Record) bool {
	cur, err := LoadRecord(rec.ID)
	if err != nil || cur.Status == "running" {
		return false
	}
	*rec = cur
	return true
}

// failHeldContract fails the working contract holder currently holds, cancelled; none is not an error.
func failHeldContract(holder string) error {
	_, err := contract.Update(holder, func(c contract.Contract) (contract.Contract, error) {
		if c.State() != contract.StateWorking || len(c.Holders) == 0 || c.Holders[len(c.Holders)-1] != holder {
			return c, nil
		}
		return c.Fail(contract.ReasonCancelled)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// errNotSignalled marks a stopJob failure before the cancel was recorded as signalled, the only one that rolls it back.
var errNotSignalled = errors.New("no signal sent")

// stopJob signals rec's verified job process until it is gone; tests swap it to settle the record in between.
var stopJob = func(rec *Record) error {
	if err := checkJobPID(rec); err != nil {
		return fmt.Errorf("%w: %w", errNotSignalled, err)
	}
	return escalate(rec.PID, rec.ID)
}

// checkJobPID refuses to signal a rec.PID that is a foreground run or a reused pid.
func checkJobPID(rec *Record) error {
	argv, err := jobArgvSettled(rec)
	if err != nil {
		return fmt.Errorf("dispatch %q: cannot read pid %d command line: %w", rec.ID, rec.PID, err)
	}
	if !isOwnArgv(argv, rec) {
		foreground := (slices.Contains(argv, "dispatch") || slices.Contains(argv, "ask")) && !slices.Contains(argv, "--job")
		if rec.Log == "" || foreground {
			return fmt.Errorf("dispatch %q is a foreground run; interrupt it in its own terminal", rec.ID)
		}
		return fmt.Errorf("dispatch %q: pid %d is a different program (pid reused); not signalling it", rec.ID, rec.PID)
	}
	if !sameStart(rec) {
		return fmt.Errorf("dispatch %q: pid %d is not the process spawned for it (pid reused); not signalling it", rec.ID, rec.PID)
	}
	return nil
}

// sameStart reports whether rec.PID still has the start time recorded at spawn; no recorded time fails closed.
func sameStart(rec *Record) bool {
	if rec.PIDStart == "" {
		return false
	}
	got, err := proc.StartTime(rec.PID)
	return err == nil && got == rec.PIDStart
}

// cancelGrace is how long escalate waits after SIGINT before sending SIGKILL; a var so tests can shorten it.
var cancelGrace = 5 * time.Second

// killWait is how long escalate waits after SIGKILL before reporting the pid as stuck; tests shorten it.
var killWait = 2 * time.Second

// pollStep paces waitGone and jobArgvSettled; a var so tests can shorten it.
var pollStep = 100 * time.Millisecond

// StubPollStepForTest sets pollStep to d for another package's tests; the returned func restores it.
func StubPollStepForTest(d time.Duration) (restore func()) {
	old := pollStep
	pollStep = d
	return func() { pollStep = old }
}

// procTable is the process table escalate reads to see group members outlive their leader; tests swap it.
var procTable = proc.List

// escalate sends SIGINT, waits cancelGrace, then SIGKILL and waits killWait more; errors if pid's group outlives both.
func escalate(pid int, id string) error {
	if err := signalCancel(id); err != nil { // before the signal: a death between the two must read as cancelled
		return fmt.Errorf("%w: %w", errNotSignalled, err)
	}
	if err := interrupt(pid); err != nil { // signalled stays: nothing voids or clears it
		return err
	}
	if waitGone(pid, cancelGrace) {
		return nil
	}
	if err := kill(pid); err != nil {
		return err
	}
	if !waitGone(pid, killWait) {
		return fmt.Errorf("dispatch %q still running after SIGKILL", id)
	}
	return nil
}

// waitGone polls up to d for pid and every other member of its process group to be gone.
func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if groupGone(pid) {
			return true
		}
		time.Sleep(pollStep)
	}
	return groupGone(pid)
}

// groupGone reports pid dead and group pid empty by signal-0 probe and table scan (proc.List is empty under go test).
func groupGone(pid int) bool {
	if proc.Alive(pid) || proc.GroupAlive(pid) {
		return false
	}
	procs, err := procTable(proc.DispatchIDEnv)
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(procs, func(p proc.Info) bool { return p.PGID == pid })
}

// wavesJobAgent is the job-only agent name of a detached `ask --waves` runner; it is not a launchable agent.
const wavesJobAgent = "waves"

// checkAgent errors when name is neither a registered agent nor the job-only waves runner.
func checkAgent(name string) error {
	if _, ok := LookupSchema(name); !ok && name != wavesJobAgent {
		return fmt.Errorf("unknown agent %q", name)
	}
	return nil
}

// Row is one background-job line for `claude-code agents status`.
type Row struct {
	ID       string
	Status   string // running | lost | ok | error | partial | stalled | quota
	Elapsed  string
	Preview  string
	Session  string
	Error    string `json:",omitempty"`       // the failed dispatch's redacted error text
	Progress string `json:",omitempty"`       // "part 2/3" while a split review runs
	Cutoff   string `json:",omitempty"`       // how a cut-off run ended: deadline, stall, idle, cancelled, auth-retry
	Live     string `json:"live,omitempty"`   // a running row's progress line
	Report   string `json:"report,omitempty"` // the report file `memory report --job` stored

	Parent string      `json:"parent,omitempty"`
	Depth  int         `json:"depth,omitempty"`
	Usage  *wire.Usage `json:"usage,omitempty"`

	Type      string    `json:"type,omitempty"`
	Runner    string    `json:"runner,omitempty"`
	ToolStats ToolStats `json:"tool_stats,omitempty"`
}

// Observed is what the harness itself recorded about a dispatch, apart from the agent's own account.
type Observed struct {
	Parent   string      `json:"parent,omitempty"`
	Depth    int         `json:"depth,omitempty"`
	Usage    *wire.Usage `json:"usage,omitempty"`
	Model    string      `json:"model,omitempty"`
	Route    string      `json:"route,omitempty"`
	Duration string      `json:"duration,omitempty"`
	State    string      `json:"state,omitempty"`
	Files    *int        `json:"files,omitempty"` // files the run changed; nil: not observed
}

// ObservedOf is rec's harness-observed facts, taken from the record alone.
func ObservedOf(rec Record) *Observed {
	o := &Observed{Parent: rec.Parent, Depth: rec.Depth, Usage: rec.Usage, Model: cmp.Or(rec.Model, rec.Invoked),
		Route: route.Join(rec.Route.Provider, rec.Route.Profile), State: rec.Status}
	if rec.DurationMs > 0 {
		o.Duration = roundedRun(rec)
	}
	if n, _ := wroteCount(rec); rec.Wrote != nil {
		o.Files = &n
	}
	return o
}

// roundedRun is rec's recorded run time to the second.
func roundedRun(rec Record) string {
	return (time.Duration(rec.DurationMs) * time.Millisecond).Round(time.Second).String()
}

// wroteCount is how many files rec.Wrote names and whether the list was cut at its cap.
func wroteCount(rec Record) (int, bool) {
	if rec.Wrote == nil {
		return 0, false
	}
	n := len(*rec.Wrote)
	if n > 0 && (*rec.Wrote)[n-1] == WroteTruncated {
		return n - 1, true
	}
	return n, false
}

// ObservedLine is the one-line `observed:` footer ("3 files · 41k tok · depth 1 · 2m10s"), or "" for a legacy record.
func ObservedLine(rec Record) string {
	var parts []string
	if n, more := wroteCount(rec); rec.Wrote != nil {
		plus := ""
		if more {
			plus = "+"
		}
		parts = append(parts, fmt.Sprintf("%d%s files", n, plus))
	} else if rec.TreeChanged != nil {
		parts = append(parts, fmt.Sprintf("%d files changed in a shared tree", len(*rec.TreeChanged)))
	}
	if u := rec.Usage; u != nil {
		if t := int64(u.Total()); t > 0 {
			parts = append(parts, textutil.CompactCount(t)+" tok")
		}
	}
	if rec.Depth > 0 {
		parts = append(parts, fmt.Sprintf("depth %d", rec.Depth))
	}
	if len(parts) == 0 {
		return ""
	}
	if rec.DurationMs > 0 {
		parts = append(parts, roundedRun(rec))
	}
	return textutil.Truncate("observed: "+strings.Join(parts, " · "), 80)
}

// Detail is a status row's tail: progress and preview, or the preview plus the one-line error text.
func (r Row) Detail() string {
	d := cmp.Or(r.Live, r.Preview)
	if r.Cutoff != "" {
		d = "(" + r.Cutoff + ") " + d
	}
	if r.Progress != "" {
		d = "[" + r.Progress + "] " + d
	}
	if r.Error != "" {
		d += " -- " + textutil.PreviewRedacted(r.Error, 300)
	}
	if r.Report != "" {
		d += " report: " + r.Report
	}
	return d
}

// Status lists rows for name's jobs in cwd's repo (all repos when all is set), newest first; ref narrows via Resolve.
func Status(ctx context.Context, name, cwd, ref string, all bool) ([]Row, error) {
	if err := checkAgent(name); err != nil {
		return nil, err
	}
	recs := list(ctx, name, cwd, ref, all)
	if ref != "" {
		rec, err := resolveRecord(recs, ref, nil)
		if err != nil {
			return nil, err
		}
		recs = []Record{rec}
	}
	rows := make([]Row, len(recs))
	for i, r := range recs {
		rows[i] = toRow(r)
	}
	return rows, nil
}

// resolveJob is resolveRecord over name's jobs; an explicit ref resolves across repos, the default stays local.
func resolveJob(ctx context.Context, name, cwd, ref string, pred func(Record) bool) (Record, error) {
	if err := checkAgent(name); err != nil {
		return Record{}, err
	}
	return resolveRecord(list(ctx, name, cwd, ref, false), ref, pred)
}

// ResolveJob is name's job ref (default: its newest job in cwd's repo), running or finished.
func ResolveJob(ctx context.Context, name, cwd, ref string) (Record, error) {
	return resolveJob(ctx, name, cwd, ref, nil)
}

// JobResult returns ref's record (default: newest finished) and its log text; a running match errors.
func JobResult(ctx context.Context, name, cwd, ref string) (Record, string, error) {
	rec, err := resolveJob(ctx, name, cwd, ref, func(r Record) bool { return r.Status != "running" })
	if err != nil {
		return Record{}, "", err
	}
	if rec.Status == "running" {
		return Record{}, "", fmt.Errorf("job %s is still running", rec.ID)
	}
	log, _ := os.ReadFile(rec.Log) // best-effort: a missing log still returns the record
	return rec, string(log), nil
}

type CancelResult struct {
	Record
	AlreadyFinished bool
}

func CancelJob(ctx context.Context, name, cwd, ref string) (CancelResult, error) {
	rec, err := resolveJob(ctx, name, cwd, ref, func(r Record) bool { return r.Alive() })
	if err != nil {
		return CancelResult{}, err
	}
	if rec.Status != "running" { // nothing to stop: an error, so `cancel && …` never reads it as a cancel
		return CancelResult{}, fmt.Errorf("job %s already finished: %s", rec.ID, rec.Status)
	}
	if !rec.Alive() {
		return CancelResult{}, fmt.Errorf("job %s is not running", rec.ID)
	}
	applied, err := cancel(&rec)
	if err != nil {
		return CancelResult{}, err
	}
	if rec.Status == "running" {
		return CancelResult{}, fmt.Errorf("job %s is still running", rec.ID)
	}
	return CancelResult{Record: rec, AlreadyFinished: !applied}, nil
}

// StatusLine is LogLine with a running row's progress fragment in place of the prompt preview.
func (r Record) StatusLine() string {
	if r.Status != "running" {
		return r.LogLine()
	}
	now := time.Now()
	live := ProgressOf(r, now).Fragment(progressWidth)
	r.Request.Prompt = ""
	head, rest, _ := strings.Cut(r.LogLine(), "\n")
	return strings.TrimRight(head, " ") + "  " + live + "\n" + rest
}

// toRow derives a status Row from a dispatch record; redaction matches Record.LogLine.
func toRow(r Record) Row {
	status := r.Outcome()
	elapsed := r.Elapsed()
	if status == "running" || status == "lost" {
		elapsed = time.Since(r.Time).Round(time.Second).String()
	}
	preview := textutil.PreviewRedacted(r.Request.Prompt, 60)
	if status == "lost" && r.Error == "" {
		r.Error = LostError + r.LostProcessDetail()
	}
	live := ""
	if status == "running" {
		live = ProgressOf(r, time.Now()).Line(progressWidth)
	}
	return Row{Live: live, ID: r.ID, Status: status, Elapsed: elapsed, Preview: preview, Session: r.SessionID,
		Error: textutil.RedactSecrets(r.Error), Progress: r.Progress, Cutoff: r.Cutoff,
		Parent: r.Parent, Depth: r.Depth, Usage: r.Usage, Report: r.Report,
		Type: r.Type, Runner: r.Runner, ToolStats: r.ToolStats}
}

// interrupt sends SIGINT to pid's process group and pid.
var interrupt = func(pid int) error { return proc.SignalGroup(pid, syscall.SIGINT) }

// kill sends SIGKILL to pid's process group and pid; the caller verifies termination by polling.
func kill(pid int) error { return proc.SignalGroup(pid, syscall.SIGKILL) }
