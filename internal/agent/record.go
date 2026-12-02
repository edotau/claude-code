package agent

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/inflight"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// dispatchSchema versions the dispatch record file.
const dispatchSchema = 1

var dispatchFormat = schemas.Register(schemas.Format{
	Name: "dispatch-record", Owner: "internal/agent", Kind: schemas.Record, Version: dispatchSchema,
	Glob:    func() string { return filepath.Join(paths.DispatchDir(), "*.json") },
	New:     func() any { return new(Record) },
	Clean:   "dispatch-log",
	Migrate: schemas.SameShape,
})

// FailKind values: what a failed record blames, for the routing fit table.
const (
	FailAvailability = "availability"
	FailQuality      = "quality"
	FailPolicy       = "policy"    // refused before start by a permission or brief rule: not the model's fault
	FailCancelled    = "cancelled" // stopped on request: not a failure of the model or the harness
)

// Record is one `ask` dispatch: written as "running" before the run, so a killed run stays visible.
type Record struct {
	Schema         int         `json:"schema"`
	ID             string      `json:"id"`
	Time           time.Time   `json:"time"`
	Agent          string      `json:"agent"`
	Request        RunOptions  `json:"request"`
	Status         string      `json:"status"`               // running | ok | error | partial | stalled | quota
	Experiment     string      `json:"experiment,omitempty"` // the one trial the run carries (pi: rtk-wrap|codemode|none)
	Role           string      `json:"role,omitempty"`       // owner | fleet, from a Tier: line in the prompt; "" for a no-model action
	Error          string      `json:"error,omitempty"`
	FailKind       string      `json:"fail_kind,omitempty"`      // availability | quality | policy | cancelled; empty when the run succeeded
	Cutoff         string      `json:"cutoff,omitempty"`         // deadline | stall | idle | cancelled | auth-retry; set on a cut-off run
	Provider       string      `json:"-"`                        // the profile that answered; stored as ran_route.profile
	Type           string      `json:"type,omitempty"`           // the agent type of the model that ran (models.AgentType)
	Runner         string      `json:"runner,omitempty"`         // "pi" when the pi runner carried Agent's run; "" when Agent ran itself
	Model          string      `json:"model,omitempty"`          // as the agent reported it; may be empty
	Invoked        string      `json:"invoked_model,omitempty"`  // the model the last hop was asked to run; RunOptions keeps the original
	Reported       string      `json:"reported_model,omitempty"` // the id the final attempt's vendor stream named; "" when none
	SessionID      string      `json:"session_id,omitempty"`
	DurationMs     int64       `json:"duration_ms,omitempty"`
	FirstEventMs   int64       `json:"first_event_ms,omitempty"` // spawn to the first stream event, ms
	Proxy          string      `json:"proxy,omitempty"`          // the proxy route label the final attempt ran through
	Fallback       string      `json:"fallback_from,omitempty"`  // the original agent's name, when it ran instead
	FallbackReason string      `json:"fallback_reason,omitempty"`
	FallbackKind   string      `json:"fallback_kind,omitempty"` // the failure the local hop took over (retry.Kind.String())
	RanAs          string      `json:"ran_as,omitempty"`        // the agent that answered, when a fallback dispatch did
	Repo           string      `json:"repo,omitempty"`          // main checkout root the job belongs to
	RanRoute       route.Route `json:"ran_route,omitzero"`      // the row that answered: provider, profile, identity
	RanIdentity    string      `json:"-"`                       // sp | user, the identity the proxy last served; stored as ran_route.identity
	Attempts       []wire.Hop  `json:"attempts,omitempty"`      // every hop of a re-picked or moved run; absent for a one-hop run
	Route          route.Route `json:"route,omitzero"`          // overlay confinement at launch, so a running job shows where it is going
	Account        string      `json:"billing_key,omitempty"`   // the account key the run is charged to; moves with the hop
	PID            int         `json:"pid,omitempty"`           // pid of the detached `claude-code agents ask --job` child
	PPID           int         `json:"ppid,omitempty"`          // parent pid at launch or claim, before reparenting
	PGID           int         `json:"pgid,omitempty"`          // process group at launch or claim
	PIDStart       string      `json:"pid_start,omitempty"`     // proc.StartTime of PID at spawn: tells a reused pid apart
	Cancel         *CancelInfo `json:"cancel,omitempty"`        // the cancel state machine; changes only through its transitions
	Resumer        *Claim      `json:"resumer,omitempty"`       // the re-send claim state machine; changes only through its transitions
	Background     bool        `json:"background,omitempty"`    // set only by the `ask --background` spawn
	Log            string      `json:"log,omitempty"`           // absolute path of the job's combined stdout+stderr log
	Activity       *Activity   `json:"activity,omitempty"`      // running only: usage, tool calls and last event time so far
	ToolStats      ToolStats   `json:"tool_stats,omitempty"`    // per tool name: calls, errors, total ms
	Progress       string      `json:"progress,omitempty"`      // "part 2/3"
	Owner          int         `json:"owner,omitempty"`         // launching Claude Code session pid (inflight.SessionOwner)
	Launcher       string      `json:"launcher,omitempty"`      // Claude Code session id that launched the root dispatch
	Host           string      `json:"host,omitempty"`          // ask --host: the ssh host the dispatch ran on
	FallbackPolicy string      `json:"fallback_mode,omitempty"` // the --fallback mode asked for (all|agents|none)
	RoutePlan      *RoutePlan  `json:"route_plan,omitempty"`    // the dispatch's one routing decision; nil on an old record
	RetryOf        string      `json:"retry_of,omitempty"`      // ask --retry --background: the retried id; its --job child replays RoutePlan
	Live           bool        `json:"live,omitempty"`          // ask --live: a claude session held open on <id>.sock
	TaskID         string      `json:"task_id,omitempty"`       // ask --batch: the task line's id
	BatchID        string      `json:"batch_id,omitempty"`      // ask --batch: the id shared by every task of the run
	PlanTask       string      `json:"plan_task,omitempty"`     // ask --batch: the task line's optional plan_task
	Preflight      *Preflight  `json:"preflight,omitempty"`     // what the preflight failed or skipped, and what it chose
	Wrote          *[]string   `json:"wrote,omitempty"`         // files the run changed, absolute; nil: not observed
	Cwd            string      `json:"cwd,omitempty"`           // absolute directory a local run started in; --retry reuses it
	Tree           string      `json:"tree,omitempty"`          // git top of the working tree the run started in
	TreeChanged    *[]string   `json:"tree_changed,omitempty"`  // files changed in a tree another dispatch shared; Wrote is then nil
	TakeoverOf     string      `json:"takeover_of,omitempty"`   // a --carry takeover: the cut-off child dispatch this run finished
	Report         string      `json:"report,omitempty"`        // absolute path of the report `memory report --job` stored
	Jev            *JevShadow  `json:"jev,omitempty"`           // Open-Jev's tier and agent answers beside the keyword pick; Final is what routed
	JevPairs       []JevPair   `json:"jev_pairs,omitempty"`     // shadow "does B need A" answers for a batch's tasks; orders nothing

	Parent        string         `json:"parent,omitempty"`
	Depth         int            `json:"depth,omitempty"`
	MaxDepth      *int           `json:"max_depth,omitempty"`    // the depth cap this dispatch ran under (0 = none); nil: a legacy record, default cap
	MaxChildren   *int           `json:"max_children,omitempty"` // the caps its children inherit; an env-wiped child reads them here
	MaxTreeTokens *int           `json:"max_tree_tokens,omitempty"`
	Overlay       *StoredOverlay `json:"overlay,omitempty"` // registry row names and typed limits the run replays; nil on an old record
	Usage         *wire.Usage    `json:"usage,omitempty"`

	PreDirtyTouched *[]string `json:"predirty_touched,omitempty"` // files dirty before the run that differ after it; advisory

	stopped    *wire.StoppedAt // where the last run attempt stopped, kept for a budget mark added after it returned
	BudgetKind string          `json:"budget_kind,omitempty"` // the limit that ended the run (retry.Budget); never re-sent
	StoppedAt  *wire.StoppedAt `json:"stopped_at,omitempty"`  // a budget end: the last event, tool calls and text streamed
	Changed    []string        `json:"changed,omitempty"`     // a budget end: files changed in the lane at settle
}

// Alive reports whether this dispatch is still running, checking PID start time when recorded to detect PID reuse.
func (r Record) Alive() bool {
	if !inflight.DispatchAlive(r.Status, r.PID, r.Time) {
		return false
	}
	return r.PID <= 0 || identityLive(r.PID, r.PIDStart)
}

// Failed reports a finished dispatch that did not succeed: error, or a cut-off partial, stalled or quota run.
func (r Record) Failed() bool {
	switch r.Status {
	case "error", "lost", wire.StatusPartial, wire.StatusStalled, wire.StatusQuota:
		return true
	}
	return false
}

// Outcome is the one terminal state (ok|partial|error|quota|stalled|lost|running); a dead running record is lost.
func (r Record) Outcome() string {
	if r.Status == "running" && !r.Alive() {
		return "lost"
	}
	return r.Status
}

// ResumeHint is the one stderr line that continues r; "" for an ok run.
func ResumeHint(r Record) string {
	switch r.Outcome() {
	case "ok":
		return ""
	case "running":
		return "Resume with: claude-code agents wait " + r.ID
	}
	if r.BudgetKind != "" {
		return "Budget end: " + r.TakeOverHint()
	}
	return "Resume with: claude-code agents ask --retry " + r.ID
}

// LogPath is the dispatch's log file: Log when set, else <id>.log beside the record.
func (r Record) LogPath() string {
	return cmp.Or(r.Log, filepath.Join(paths.DispatchDir(), r.ID+".log"))
}

const lostLogPreviewRunes = 180

// LostProcessDetail adds the recorded process provenance and last safe log line.
func (r Record) LostProcessDetail() string {
	var detail string
	if r.PPID > 0 {
		detail += fmt.Sprintf("; ppid=%d", r.PPID)
	}
	if r.PGID > 0 {
		detail += fmt.Sprintf("; pgid=%d", r.PGID)
	}
	if detail != "" {
		detail += "; killer unknown"
	}
	if line := textutil.PreviewRedacted(lastLogLine(r.LogPath()), lostLogPreviewRunes); line != "" {
		detail += "; last log line: " + line
	}
	return detail
}

// EventsPath is the dispatch's NDJSON event file, <id>.events.jsonl beside the record.
func (r Record) EventsPath() string {
	return filepath.Join(paths.DispatchDir(), r.ID+paths.DispatchEventsSuffix)
}

const AgyLogSuffix = ".agy.log"

// AgyLogPath is agy's own log for dispatch id, <id>.agy.log beside the record.
func AgyLogPath(id string) string {
	return filepath.Join(paths.DispatchDir(), id+AgyLogSuffix)
}

// DispatchIDOf is the dispatch record id ctx carries, "" outside a dispatch.
func DispatchIDOf(ctx context.Context) string {
	id, _ := ctx.Value(dispatchIDKey{}).(string)
	return id
}

// dispatchKeep bounds the log after pruning once the margin is exceeded.
var dispatchKeep = 2000

// DispatchKeep is how many newest dispatch records pruning keeps; `claude-code clean` never sweeps them.
func DispatchKeep() int { return dispatchKeep }

const dispatchPruneMargin = 20

const DefaultMaxDispatchDepth = 5

const maxDispatchDepthEnv = "HARNESS_DISPATCH_MAX_DEPTH"

// LatestChild is the newest record whose parent is id; only records stamped no earlier than id are read.
func LatestChild(parent string) (Record, bool) {
	dir := paths.DispatchDir()
	names, _ := recordNames(dir)
	for _, n := range slices.Backward(names) {
		if n < parent {
			break
		}
		if r, err := readRecord(filepath.Join(dir, n)); err == nil && r.Parent == parent {
			return r, true
		}
	}
	return Record{}, false
}

// MarkTakeover links id's record as the run that finished the cut-off dispatch of.
func MarkTakeover(id, of string) error {
	_, _, err := updateRecord(id, func(r Record) (Record, bool) { r.TakeoverOf = of; return r, true })
	return err
}

// NewRecord stamps an id that sorts by time and names the agent: 20261016T210512.123-codex.
func NewRecord(name string, req RunOptions, now time.Time) Record {
	req.EnvNames = envNames(req.Env)
	if req.Values != nil {
		req.Values = req.Values.Merge(nil)
	}
	ctx := valuesContext(context.Background(), req.Values)
	parent := proc.Value(ctx, proc.DispatchIDEnv)
	depth, maxDepth := lineage(ctx, parent)
	provider, profile, _ := router.OverlayRoute(ctx)
	children, treeTokens := dispatchLimit(ctx, maxDispatchChildrenEnv, DefaultMaxDispatchChildren), dispatchLimit(ctx, maxTreeTokensEnv, DefaultMaxTreeTokens)
	rec := Record{Schema: dispatchSchema, ID: recordID(now, name), Time: now.UTC(), Agent: name, Request: req, Status: "running",
		Parent: parent, Depth: depth, MaxDepth: &maxDepth, MaxChildren: &children, MaxTreeTokens: &treeTokens,
		Route: route.Route{Provider: provider, Profile: profile}, Experiment: experimentOf(name, req), Role: string(dispatchRole(context.Background(), req.Prompt))}
	rec.Launcher = launcherSession(ctx, parent)
	rec.Overlay = storeOverlay(rec)
	return rec
}

// launcherSession is the launching session's env id for a top-level dispatch; a child keeps its parent record's.
func launcherSession(ctx context.Context, parent string) string {
	if parent == "" {
		return proc.Value(ctx, paths.SessionIDEnv)
	}
	pr, _ := parentRecord(parent)
	return pr.Launcher
}

// Experimenter is an optional Driver method: the trial a run of req carries, for the record.
type Experimenter interface {
	Experiment(req RunOptions) string
}

func experimentOf(name string, req RunOptions) string {
	d, _ := driverFor(name)
	if x, ok := d.(Experimenter); ok {
		return x.Experiment(req)
	}
	return ""
}

// ClaimRecord is NewRecord with its id reserved on disk: the allocator for every new dispatch (ask, batch, job).
func ClaimRecord(agent string, req RunOptions, now time.Time) Record {
	return claimRecord(NewRecord(agent, req, now))
}

// DispatchClaimEnv names the private, exclusive-create ID file used by a hook launch.
const DispatchClaimEnv = "CLAUDE_CODE_DISPATCH_CLAIM"

func ClaimDispatchID(path, id string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(id)
	return errors.Join(err, f.Close())
}

// claimRecord gives rec an unheld id by linking the running record to <id>.json (EEXIST bumps the stamp); fails open.
func claimRecord(rec Record) Record {
	dir := paths.DispatchDir()
	if os.MkdirAll(dir, 0o700) != nil {
		return rec
	}
	for {
		body, err := rec.encode()
		if err != nil {
			return rec
		}
		err = writeActive(dir, rec.ID, rec.Status == "running", true, func() error {
			tmp, terr := os.CreateTemp(dir, ".claim-*")
			if terr != nil {
				return terr
			}
			_, werr := tmp.Write(body)
			terr = errors.Join(werr, tmp.Close())
			if terr == nil {
				terr = os.Link(tmp.Name(), filepath.Join(dir, rec.ID+".json"))
			}
			_ = os.Remove(tmp.Name()) // a failed claim leaves this churn uncertified: readers rescan
			return terr
		})
		if err == nil {
			return rec
		}
		if !errors.Is(err, os.ErrExist) {
			return rec
		}
		rec.Time = rec.Time.Add(time.Millisecond)
		rec.ID = recordID(rec.Time, rec.Agent)
	}
}

// ErrJobNotFresh marks a --job record that is finished or already claimed by a live runner.
var ErrJobNotFresh = errors.New("not a fresh background job")

// ClaimJob marks a fresh running job record as this process's under the record's lock; a loser gets ErrJobNotFresh.
func ClaimJob(id string) (Record, error) {
	r, err := LoadRecord(id)
	if err != nil {
		return r, err
	}
	process := Record{PID: os.Getpid()}
	process.stampProcessGroup()
	err = withRecordLock(paths.DispatchDir(), r.ID, func(path string, wasCurrent bool) error {
		var lerr error
		if r, lerr = readRecord(path); lerr != nil {
			return lerr
		}
		underLockHook("claim-job")
		if err := checkJobClaim(r, process.PID); err != nil {
			return err
		}
		if r, lerr = r.voidClaim(); lerr != nil {
			return lerr
		}
		r.PID, r.PIDStart = process.PID, ""
		r.PPID, r.PGID = process.PPID, process.PGID
		return r.saveLocked(wasCurrent)
	})
	return r, err
}

func checkJobClaim(r Record, pid int) error {
	// The spawner noted this pid, but no runner has claimed it yet (a claim stamps PPID).
	spawned := r.PID == pid && r.PPID == 0
	if r.taken() {
		return fmt.Errorf("--job %s: already taken over by a re-send, %w", r.ID, ErrJobNotFresh)
	}
	if r.Status != "running" || r.cancelled() || (r.PID != 0 && !spawned && holderLive(r)) {
		return fmt.Errorf("--job %s: record is %s (pid %d), %w", r.ID, r.Status, r.PID, ErrJobNotFresh)
	}
	return nil
}

func (r *Record) stampProcessGroup() {
	r.PPID, r.PGID = os.Getppid(), processGroup(r.PID)
}

// RepairDead applies fix to id's record under its lock if it is still a dead running one; false when it is not.
func RepairDead(id string, fix func(Record) Record) (Record, bool, error) {
	return updateRunning(id, true, fix)
}

// UpdateRunning applies fix to id's record under its lock if it is still running, live or dead; false when it is not.
func UpdateRunning(id string, fix func(Record) Record) (Record, bool, error) {
	return updateRunning(id, false, fix)
}

// NotePID saves rec's pid and start time on its running record; unless force, only over a pid no runner claimed.
func NotePID(rec Record, force bool) error {
	_, _, err := UpdateRunning(rec.ID, func(r Record) Record {
		if force || r.PID == 0 {
			r.PID, r.PIDStart = rec.PID, rec.PIDStart
		}
		return r
	})
	return err
}

func updateRunning(id string, deadOnly bool, fix func(Record) Record) (Record, bool, error) {
	return updateRecord(id, func(r Record) (Record, bool) {
		if r.Status != "running" || (deadOnly && r.Alive()) {
			return r, false
		}
		return fix(r), true
	})
}

// NotePick stores the model routing picked in ctx's running dispatch record, so a live run shows it, never `auto`.
func NotePick(ctx context.Context, model string) {
	if id := DispatchIDOf(ctx); id != "" && model != "" && !Peeking(ctx) {
		_, _, _ = updateRecord(id, func(r Record) (Record, bool) {
			changed := r.Status == "running" && r.Model != model // an unchanged pick writes nothing
			if changed {
				r.Model = model
			}
			return r, changed
		})
	}
}

// NoteProxy stores the chosen proxy route label on id's running record, so a live run shows its proxy.
func NoteProxy(id, label string) {
	if id == "" || label == "" {
		return
	}
	_, _, err := updateRecord(id, func(r Record) (Record, bool) {
		changed := r.Status == "running" && r.Proxy != label
		if changed {
			r.Proxy = label
		}
		return r, changed
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "dispatch %s proxy %s not recorded: %v\n", id, label, err)
	}
}

// withPick fills an unreported model of an auto hop from the pick NotePick stored.
func withPick(ctx context.Context, req RunOptions, res wire.Result) wire.Result {
	if id := DispatchIDOf(ctx); id != "" && res.Model == "" && (req.AutoModel || IsAuto(req.Model)) {
		if rec, err := LoadRecord(id); err == nil {
			res.Model = rec.Model
		}
	}
	return res
}

// noteAccount charges the running dispatch ctx carries to account, so admission counts the account that runs it.
func noteAccount(ctx context.Context, account string, notify func(string)) {
	id := DispatchIDOf(ctx)
	if id == "" {
		return
	}
	// each real attempt starts with no proxy: a direct or own-login hop must not keep the last hop's route
	_, _, err := updateRecord(id, func(r Record) (Record, bool) {
		if r.Status != "running" || ((account == "" || r.Account == account) && r.Proxy == "") {
			return r, false
		}
		r.Proxy = ""
		if account != "" {
			r.Account = account
		}
		return r, true
	})
	if err != nil && notify != nil {
		notify(fmt.Sprintf("dispatch %s account %s not recorded: %v", id, account, err))
	}
}

// withRecordLock acquires id's record lock and reports whether .indexed covers dir once the lock is held.
func withRecordLock(dir, id string, fn func(path string, wasCurrent bool) error) error {
	path := filepath.Join(dir, id+".json")
	if _, err := os.Stat(path + ".lock"); errors.Is(err, fs.ErrNotExist) {
		preserveActiveIndex(dir, func() { // pre-create so taking the lock leaves dir's mtime alone
			if f, ferr := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600); ferr == nil {
				_ = f.Close()
			}
		})
	}
	return paths.WithFileLock(path, func() error { return fn(path, activeIndexCurrent(dir)) })
}

// updateRecord is the one record-update path: fix runs under the record lock; cancel and claim carry over from disk.
func updateRecord(id string, fix func(Record) (Record, bool)) (Record, bool, error) {
	var r Record
	var applied bool
	err := withRecordLock(paths.DispatchDir(), id, func(path string, wasCurrent bool) error {
		prev, lerr := readRecord(path)
		if lerr != nil {
			return lerr
		}
		underLockHook("update")
		if r, applied = fix(prev); !applied {
			return nil
		}
		r = carryState(prev, r)
		return r.saveLocked(wasCurrent)
	})
	return r, applied, err
}

// recordID is the id NewRecord stamps for agent at now.
func recordID(now time.Time, agent string) string {
	return now.UTC().Format("20060102T150405.000") + "-" + agent
}

// encode is the record's JSON, schema stamped.
func (r Record) encode() ([]byte, error) {
	r.Schema = dispatchSchema
	return json.MarshalIndent(r, "", "  ")
}

// Save writes the record (0600) under its lock; cancel and claim come from the record on disk, never this snapshot.
func (r Record) Save() error {
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return withRecordLock(dir, r.ID, func(path string, wasCurrent bool) error {
		if cur, err := readRecord(path); err == nil {
			r = carryState(cur, r)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return r.saveLocked(wasCurrent)
	})
}

// saveLocked writes r under the record lock (keeping prompt verbatim for retry) and prunes past dispatchKeep.
func (r Record) saveLocked(wasCurrent bool) error {
	r.stampOwnStart()
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, r.ID+".json")
	old, readErr := os.ReadFile(path)
	if r.Report == "" && readErr == nil { // a stale snapshot never drops the report `memory report --job` stored
		if cur, err := decodeRecord(old); err == nil {
			r.Report = cur.Report
		}
	}
	b, err := r.encode()
	if err != nil {
		return err
	}
	err = writeActive(dir, r.ID, r.Status == "running", wasCurrent, func() error {
		if readErr != nil || !bytes.Equal(old, b) { // identical bytes skip the temp write, fsync and rename
			return paths.AtomicWrite(path, b, 0o600)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if errors.Is(readErr, fs.ErrNotExist) { // only a new record can push the dir over the cap
		pruneThrottled(dir, r.ID)
	}
	return nil
}

const pruneStampFile = ".prune.stamp"

var pruneCooldown = 10 * time.Minute

// preserveActiveIndex keeps a current .indexed sentinel valid across one short non-record sidecar write in dir.
// It holds the active-index lock, so no record write can land between fn and the re-certify.
func preserveActiveIndex(dir string, fn func()) {
	ran := withActiveLock(dir, func() error {
		indexed := activeIndexCurrent(dir)
		fn()
		if indexed && indexedExists(dir) {
			certifyActiveIndexed(dir, dirMtime(dir))
		}
		return nil
	})
	if !ran {
		fn()
		dropActiveIndexed(dir)
	}
}

// pruneThrottled gates pruneDispatches behind a stamp file so rapid saves skip full directory scans.
func pruneThrottled(dir string, keep ...string) {
	stamp := filepath.Join(dir, pruneStampFile)
	if pruneCooldown > 0 {
		if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < pruneCooldown {
			return
		}
	}
	preserveActiveIndex(dir, func() { _ = os.WriteFile(stamp, nil, 0o600) })
	pruneDispatches(dir, keep...) // a removal leaves .indexed stale: a raw write during a long scan must not be certified
}

// activeDir is the sidecar directory holding one marker file per running dispatch record.
func activeDir(dir string) string { return filepath.Join(dir, "active") }

// activeGen counts dispatch-dir mutations observed while an index rebuild is in progress.
var activeGen atomic.Uint64

// noteActiveGen records that dir changed; a rebuild compares it before certifying .indexed.
func noteActiveGen() { activeGen.Add(1) }

// withActiveLock runs fn holding dir/active.lock and reports whether it ran; a lock error leaves the index untouched.
func withActiveLock(dir string, fn func() error) bool {
	if os.MkdirAll(dir, 0o700) != nil {
		return false
	}
	ran := false
	// WithFileLock appends .lock, so the file is <dir>/active.lock, beside (not inside) active/.
	_ = paths.WithFileLock(filepath.Join(dir, "active"), func() error { ran = true; return fn() })
	return ran
}

// writeActive runs a record write and its marker sync under one active-index lock hold, so no other record write
// lands between them; a lock failure still writes and drops .indexed. The returned error is write's.
func writeActive(dir, id string, running, wasCurrent bool, write func() error) error {
	var werr error
	ran := withActiveLock(dir, func() error {
		current := wasCurrent && activeIndexCurrent(dir) // a dir change since the record lock was taken is not ours
		if write != nil {
			if werr = write(); werr != nil {
				return nil
			}
		}
		noteActiveGen()
		syncActiveMarkerLocked(dir, id, running, current, dirMtime(dir))
		return nil
	})
	if !ran {
		dropActiveIndexed(dir)
		if write != nil {
			werr = write()
		}
		noteActiveGen()
		dropActiveIndexed(dir)
	}
	return werr
}

// syncActiveMarker syncs id's marker for a record the caller already wrote; Save never fails on it.
func syncActiveMarker(dir, id string, running, wasCurrent bool) {
	_ = writeActive(dir, id, running, wasCurrent, nil)
}

// syncActiveMarkerLocked writes or removes id's marker; mark is dir's mtime right after the caller's own write.
func syncActiveMarkerLocked(dir, id string, running, wasCurrent bool, mark time.Time) {
	if id == "" || dir == "" {
		return
	}
	if os.MkdirAll(activeDir(dir), 0o700) != nil {
		dropActiveIndexed(dir)
		return
	}
	wasCurrent = wasCurrent && !dirAfter(dir, mark) // a raw (unlocked) writer after mark
	if !wasCurrent && !activeIndexCurrent(dir) {
		dropActiveIndexed(dir) // a raw writer or prior failure: do not certify a partial index
	}
	marker := filepath.Join(activeDir(dir), id+".json")
	if !running {
		finishMarker(dir, os.Remove(marker), wasCurrent, mark)
		return
	}
	finishMarker(dir, os.WriteFile(marker, nil, 0o600), wasCurrent, mark)
}

// finishMarker drops .indexed when the marker write failed; a missing marker on stop is success.
func finishMarker(dir string, err error, wasCurrent bool, mark time.Time) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		dropActiveIndexed(dir)
		return
	}
	refreshActiveIndexed(dir, wasCurrent, mark)
}

// stampOwnStart records this process's start time when it saves its own pid and none is on file (a --job child).
func (r *Record) stampOwnStart() {
	if r.PID == os.Getpid() && r.PIDStart == "" {
		r.PIDStart, _ = proc.StartTime(r.PID) // "" on failure: Cancel then refuses to signal this pid
	}
}

// Elapsed is the run time as text; "" for a record with no duration (running, or written before duration_ms).
func (r Record) Elapsed() string {
	if r.DurationMs <= 0 {
		return ""
	}
	return (time.Duration(r.DurationMs) * time.Millisecond).String()
}

// LogLine renders r as one `agents status` row plus a fallback line; the prompt preview is scrubbed of credentials.
func (r Record) LogLine() string {
	tools := ""
	if r.Request.Tools {
		tools = " tools"
	}
	if r.Cutoff != "" {
		tools += " [" + r.Cutoff + "]"
	}
	agentCol := RowLabel(r)
	if r.Fallback != "" && RunnerOf(r) == "" {
		agentCol = r.Fallback + "→" + cmp.Or(r.RanAs, "?")
	}
	elapsed := r.Elapsed()
	if r.Status == "running" {
		elapsed = time.Since(r.Time).Round(time.Second).String()
	}
	line := fmt.Sprintf("%-28s %-7s %-8s %-9s%s  %s\n", r.ID, r.Status, agentCol, elapsed, tools, textutil.PreviewRedacted(r.Request.Prompt, 60))
	if r.FallbackReason != "" {
		line += fmt.Sprintf("%-28s   fallback: %s\n", "", r.FallbackReason)
	}
	return line
}

// Finish records the outcome of the run.
func (r *Record) Finish(res wire.Result, err error, took time.Duration) {
	r.FailKind, r.Cutoff, r.BudgetKind = "", "", ""
	if err == nil {
		r.StoppedAt, r.Changed = nil, nil
	}
	if j := takeJev(r.ID); j != nil {
		r.Jev = j
	}
	r.Status, r.Provider, r.Model, r.SessionID = "ok", res.Provider, res.Model, res.SessionID
	r.Invoked, r.Reported = res.Invoked, res.Reported
	r.Usage = nil
	if u := res.Usage; u != (wire.Usage{}) {
		r.Usage = &u
	}
	r.RanRoute = ranRoute(res)
	r.RanIdentity = proxy.ReadRanIdentity(r.ID)
	r.Attempts = nil
	if len(res.Hops) > 1 {
		r.Attempts = slices.Clone(res.Hops) // hop errors are redacted where hopOf builds them
	}
	r.Fallback, r.FallbackReason, r.FallbackKind = res.Fallback, textutil.RedactSecrets(res.FallbackReason), res.FallbackKind
	r.Type, r.Runner = res.Type, res.Runner
	if res.Fallback != "" || res.Agent != "" && res.Agent != r.Agent { // a fallback, or a runner executed the ask
		r.RanAs = res.Agent
	}
	r.DurationMs = took.Milliseconds()
	finishTransport(r, res.Transport)
	if err != nil {
		r.Status, r.Error, r.FailKind = "error", redact.TextSecrets(err.Error()), failKind(err) // stderrTails can hold the env master key
		r.Cutoff = CutoffOf(err)
		r.settleBudget(err)
		if slices.Contains([]string{wire.StatusPartial, wire.StatusStalled, wire.StatusQuota}, res.Status) {
			r.Status = res.Status // envelope's cutoff status: a timeout reads apart from a bad flag
		}
	}
}

func finishTransport(r *Record, transport *wire.Transport) {
	r.FirstEventMs = 0
	if transport != nil {
		r.FirstEventMs, r.Proxy = transport.FirstEventMs, transport.Proxy
	} else if r.ID != "" {
		// NoteProxy updates the running file, not this copy; keep the latest attempt's label (empty on direct fallback).
		if current, readErr := readRecord(filepath.Join(paths.DispatchDir(), r.ID+".json")); readErr == nil && current.Status == "running" {
			r.Proxy = current.Proxy
		}
	}
}

// ranRoute is the final hop's row, the value the ran-on line prints; zero when no row ran.
func ranRoute(res wire.Result) route.Route {
	for _, h := range slices.Backward(res.Hops) {
		if h.NotStarted {
			continue
		}
		provider, profile, ok := strings.Cut(h.Account, "·")
		if !ok {
			return *cmp.Or(wire.RouteObject(provider), &route.Route{Profile: provider}) // own login, e.g. opencode-go
		}
		return route.Route{Provider: provider, Profile: cmp.Or(h.Profile, profile)}
	}
	return route.Route{}
}

// MarshalJSON stores the answering route whole: provider and profile from the hops, identity from the proxy.
func (r Record) MarshalJSON() ([]byte, error) {
	type plain Record
	if r.Request.InheritedOverlay != "" {
		var inherited map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.Request.InheritedOverlay), &inherited); err != nil {
			return nil, errors.New("record: unreadable inherited overlay")
		}
		for key := range inherited {
			if strings.EqualFold(key, "set") || strings.EqualFold(key, "tokenCommand") {
				delete(inherited, key) // provenance needs the route and fence, never env values or command arguments
			}
		}
		doc, err := json.Marshal(inherited)
		if err != nil {
			return nil, err
		}
		r.Request.InheritedOverlay = string(doc)
	}
	r.RanRoute = cmp.Or(r.RanRoute, route.Route{Profile: r.Provider})
	if r.RanRoute.Provider == "" || r.RanRoute.Provider == "databricks" { // only a Databricks row has an identity
		r.RanRoute.Identity = cmp.Or(r.RanRoute.Identity, r.RanIdentity)
	}
	return json.Marshal(plain(r))
}

// UnmarshalJSON reads route as an object or a "provider:profile" string, and the keys fallback, provider, account.
func (r *Record) UnmarshalJSON(b []byte) error {
	type plain Record
	aux := struct {
		*plain
		Route       wire.LegacyRoute `json:"route"`
		RanRoute    wire.LegacyRoute `json:"ran_route"`
		OldFrom     string           `json:"fallback"`
		OldMode     string           `json:"fallback_policy"`
		OldProvider string           `json:"provider"`
		OldIdentity string           `json:"ran_identity"`
		OldAccount  string           `json:"account"`
	}{plain: (*plain)(r)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	r.Fallback = wire.Older(b, "fallback_from", r.Fallback, aux.OldFrom)
	r.FallbackPolicy = wire.Older(b, "fallback_mode", r.FallbackPolicy, aux.OldMode)
	r.Route, r.RanRoute = route.Route(aux.Route), route.Route(aux.RanRoute)
	r.Provider, r.Account = cmp.Or(r.RanRoute.Profile, aux.OldProvider), wire.Older(b, "billing_key", r.Account, aux.OldAccount)
	r.RanIdentity = cmp.Or(r.RanRoute.Identity, aux.OldIdentity)
	r.Request.readLegacyProvider()
	return nil
}

// RecordRefusal fails a never-launched ask refused at the route check: its job's record, else one new record.
func RecordRefusal(name string, req RunOptions, job *Record, err error) {
	hop := wire.Hop{Agent: name, Model: req.Model, ErrorKind: wire.ErrorKind(err), NotStarted: true}
	res := wire.Result{Agent: name, Invoked: req.Model, Hops: []wire.Hop{hop}}
	if job != nil {
		_ = job.Conclude(res, err, RunRecordedOpts{}) // a failed save must not mask the refusal
		return
	}
	rec := NewRecord(name, req, time.Now())
	rec.FallbackPolicy = req.Fallback
	rec.Finish(res, err, 0)
	rec.Attempts = res.Hops // Finish keeps attempts only past one hop
	claimRecord(rec)        // the one write is concluded; a failed claim leaves nothing behind
	pruneThrottled(paths.DispatchDir(), rec.ID)
}

// failKind: cancelled on request, policy for pre-start refusals, availability when no model answered, else quality.
func failKind(err error) string {
	if CutoffOf(err) == CutoffCancelled {
		return FailCancelled
	}
	if isPolicyRefusal(err) {
		return FailPolicy
	}
	if _, ok := errors.AsType[*PreflightError](err); ok || errors.Is(err, ErrModelRoute) {
		return FailAvailability
	}
	switch wire.ErrorKind(err) {
	case "auth", "rate_limit", "quota", "transient", "timeout", "canceled":
		return FailAvailability
	}
	return FailQuality
}

// isPolicyRefusal matches the pre-start refusals by text: they carry no sentinel.
func isPolicyRefusal(err error) bool {
	msg := err.Error()
	for _, s := range []string{"cannot enforce", "are two experiments", "edit brief needs tools"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (r *Record) finishSave(res wire.Result, err error, took time.Duration, notify func(string)) {
	r.Error = ""
	r.Finish(res, err, took)
	_, _, serr := updateRecord(r.ID, func(current Record) (Record, bool) {
		// The runner has the actual outcome; only a failed run needs the provisional reason as context.
		if err != nil && current.Failed() && current.Error != "" && current.Error != r.Error {
			r.Error += "; " + current.Error
		}
		return *r, true
	})
	if serr != nil && notify != nil {
		notify(fmt.Sprintf("dispatch %s record not saved: %v", r.ID, serr))
	}
	r.warnCutoff(notify)
	pruneThrottled(paths.DispatchDir(), r.ID)
}

// activeRecord keeps a live dispatch (see Record.Alive) and any record it cannot read out of the prune.
func activeRecord(path string) bool {
	r, err := readRecord(path)
	if err != nil {
		return true // newer schema, partial write or read error: liveness unknown, keep it and its logs
	}
	return r.Alive()
}

// readRecord reads and unmarshals one record file by its full path.
func readRecord(path string) (Record, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	return decodeRecord(b)
}

func decodeRecord(b []byte) (r Record, err error) {
	_, err = schemas.Decode(dispatchFormat, b, &r)
	return r, err
}

// recordNames lists record files oldest first (ids sort by time); a missing dir is no records.
func recordNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("dispatch dir: %w", err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	return names, nil // ReadDir already sorts by filename
}

// LoadRecord reads one record by exact id or unique id prefix.
func LoadRecord(id string) (Record, error) {
	return loadRecord(id, recordNames)
}

// loadRecord resolves id with an exact read first, then a prefix match over the names list(dir) returns.
func loadRecord(id string, list func(dir string) ([]string, error)) (Record, error) {
	if id == "" { // an empty prefix would match every record
		return Record{}, errors.New("no matching dispatch found (see claude-code agents status)")
	}
	dir := paths.DispatchDir()
	name := id + ".json"
	if id == filepath.Base(id) && !strings.Contains(id, "..") {
		if r, err := readRecord(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return r, err
		}
	}
	names, err := list(dir)
	if err != nil {
		return Record{}, fmt.Errorf("dispatch %q: %w", id, err)
	}
	var match []string
	for _, n := range names {
		if n == name {
			return readRecord(filepath.Join(dir, n))
		}
		if strings.HasPrefix(n, id) {
			match = append(match, n)
		}
	}
	if len(match) != 1 {
		return Record{}, noMatch(id, names, len(match))
	}
	return readRecord(filepath.Join(dir, match[0]))
}

// nearestIDs is up to three record ids sharing the longest prefix with id, newest first on a tie.
func nearestIDs(names []string, id string) []string {
	ids := make([]string, len(names))
	for i, n := range names {
		ids[i] = strings.TrimSuffix(n, ".json")
	}
	slices.SortStableFunc(ids, func(a, b string) int {
		return cmp.Or(commonPrefix(b, id)-commonPrefix(a, id), strings.Compare(b, a))
	})
	return ids[:min(3, len(ids))]
}

// commonPrefix is the length of the longest shared prefix of a and b.
func commonPrefix(a, b string) int {
	n := 0
	for n < min(len(a), len(b)) && a[n] == b[n] {
		n++
	}
	return n
}

// NoteReport stores path as id's report, whatever the record's status.
func NoteReport(id, path string) error {
	_, _, err := updateRecord(id, func(r Record) (Record, bool) {
		r.Report = path
		return r, true
	})
	return err
}

// namesNoModel is a served name that is no model: empty, the request auto or "<synthetic>".
func namesNoModel(m string) bool { return m == "" || m == AutoModel || strings.HasPrefix(m, "<") }

// SessionModel is the newest dispatch's plain served model and, on the asked agent's row, the record's profile.
func SessionModel(session string) (profile, model string) {
	if session == "" {
		return "", ""
	}
	_ = eachRecent(paths.DispatchDir(), jsonToken(session), func(r Record) bool {
		if r.SessionID != session {
			return true
		}
		m := cmp.Or(r.Model, r.Invoked) // the served model, not the requested alias
		if namesNoModel(m) {
			m = r.Invoked
		}
		if namesNoModel(m) {
			return true
		}
		model = m
		if r.RanAs == "" || r.RanAs == r.Fallback || r.Runner != "" { // ran on the asked agent (Fallback names it); the record's row
			profile = r.Provider
		}
		return false
	})
	return profile, model
}

// PiSession reports whether the newest dispatch that returned session ran on the pi runner, so only Pi can resume it.
func PiSession(session string) bool {
	if session == "" {
		return false
	}
	pi := false
	_ = eachRecent(paths.DispatchDir(), jsonToken(session), func(r Record) bool {
		if r.SessionID != session {
			return true
		}
		pi = r.Runner == "pi"
		return false
	})
	return pi
}

// RunRecordedOpts tunes runRecorded for the caller's stdout contract.
type RunRecordedOpts struct {
	Job      bool         // a --job child: stdout is the log, so out is dropped and the log keeps events + stderr only
	AnswerTo io.Writer    // written the final answer once the log is flushed (a job's `agents result` reads it)
	Notify   func(string) // receives non-fatal bookkeeping failures (the record not saving)
	Hold     bool         // a retried attempt: no answer, result event or Finish; the caller's Conclude does them once
}

// Conclude ends a Hold-attempt record and returns the error it recorded (a failed answer or event write).
func (r *Record) Conclude(res wire.Result, err error, o RunRecordedOpts) error {
	events := wire.NewEventLog(r.EventsPath(), r.ID)
	defer events.Close()
	return r.conclude(res, err, time.Since(r.Time), o, events.Emit)
}

// conclude is the one finish step: answer, result event, then the record save; it returns the error the record holds.
func (r *Record) conclude(res wire.Result, err error, took time.Duration, o RunRecordedOpts, emit func(wire.Event) error) error {
	if o.AnswerTo != nil && res.Answer != "" {
		if _, werr := io.WriteString(o.AnswerTo, res.Answer); werr != nil && err == nil {
			err = fmt.Errorf("write final answer: %w", werr)
		}
	}
	// the result event lands before the record leaves running, so a tail follower never exits without it
	r.settleBudget(err)
	env := wire.NewEnvelope(res, err, r.ID)
	r.stampBudget(&env)
	if rerr := emit(wire.ResultEvent(env)); rerr != nil && err == nil {
		err = rerr
	}
	r.finishSave(res, err, took, o.Notify)
	StartLaneLand(r)
	return err
}

// LaneLandJobArg starts the lane-land worker (internal/hooks/lane/laneland.go) for a finished job's id.
const LaneLandJobArg = "--internal-lane-land-job"

// StartLaneLand hands a background job that changed files to the lane-land worker; it judges the lane itself.
func StartLaneLand(r *Record) {
	wrote := r.Wrote != nil && len(*r.Wrote) > 0 || r.TreeChanged != nil && len(*r.TreeChanged) > 0
	if !r.Background || r.Tree == "" || !wrote {
		return
	}
	if self, err := paths.SelfBinary(); err == nil {
		proc.SpawnDetached(self, []string{LaneLandJobArg, r.ID}, paths.StateDir(), nil)
	}
}

// runRecorded runs one recorded dispatch (log, event file, start, run, Finish/Save, result): one pair per id.
func runRecorded(ctx context.Context, rec *Record, out wire.Sink, o RunRecordedOpts,
	run func(context.Context, wire.Sink) (wire.Result, error)) (wire.Result, error) {
	logSink := wire.NewLogSink(rec.LogPath())
	defer logSink.Close() // idempotent: covers a panic in Run
	ctx = wire.WithLog(ctx, logSink)
	ctx = withDispatchID(ctx, rec.ID, rec.Depth)
	if o.Job {
		ctx, out = wire.WithLogEvents(ctx, logSink), wire.Discard
	}
	events := wire.NewEventLog(rec.EventsPath(), rec.ID)
	defer events.Close()
	sink := wire.Multi(out, events)
	begin := time.Now()
	res := wire.Result{Agent: rec.Agent, Status: wire.StatusError}
	err := sink.Emit(wire.Event{Type: wire.EventStart, Agent: rec.Agent, DispatchID: rec.ID, Status: "running"})
	if err != nil {
		logSink.Close()
		rec.finishSave(res, err, time.Since(begin), o.Notify)
		return res, err
	}
	ctx, feed := withTokenFeed(ctx)
	tl := &tally{Sink: sink, live: startActivity(rec.ID, feed), tokens: feed}
	res, err = run(ctx, tl)
	res = stampRunner(*rec, res)
	tl.live.close()
	rec.ToolStats = tl.toolStats()
	err = withCutoffHint(err, rec, res, time.Since(begin), tl)
	logSink.Close() // flush before the answer, so tail -f never misses the last line
	if o.Hold {
		return res, err
	}
	return res, rec.conclude(res, err, time.Since(begin), o, sink.Emit)
}

// SavedEnvelope is the last result event's envelope, true only when one was found and the events file read cleanly.
func (rec Record) SavedEnvelope() (wire.Envelope, bool) {
	env, err := rec.lastResultEvent()
	if env == nil || err != nil {
		return wire.Envelope{}, false
	}
	return *env, true
}

// ResultEnvelope is the result event's envelope, or one rebuilt from rec when no result event can be read.
func (rec Record) ResultEnvelope(errw io.Writer) wire.Envelope {
	env, err := rec.lastResultEvent()
	if err != nil {
		fmt.Fprintf(errw, "agents result: %s: events unreadable, envelope may be incomplete: %v\n", rec.ID, err)
	}
	if env != nil {
		return *env
	}
	var runErr error
	res := wire.Result{Agent: rec.Agent, Provider: rec.Provider, Model: rec.Model, Invoked: rec.Invoked,
		SessionID: rec.SessionID, DurationMs: rec.DurationMs, Fallback: rec.Fallback, FallbackReason: rec.FallbackReason,
		FallbackKind: rec.FallbackKind, Type: rec.Type, Runner: rec.Runner, Asked: rec.Agent}
	if rec.Failed() {
		runErr, res.Status = fmt.Errorf("%s", rec.Error), rec.Status
	}
	if rec.Usage != nil {
		res.Usage = *rec.Usage
	}
	if rec.Proxy != "" {
		res.Transport = &wire.Transport{Attempts: 1, Proxy: rec.Proxy}
	}
	if log, err := os.ReadFile(rec.LogPath()); err == nil {
		res.Answer = string(log)
	}
	out := wire.NewEnvelope(res, runErr, rec.ID)
	rec.stampBudget(&out)
	return out
}

// ClaimAskRecord is a new ask's claimed record: depth, width and tree-token caps, owner, tree and an unheld id.
func ClaimAskRecord(ctx context.Context, name string, req RunOptions, workdir string, background bool) (Record, error) {
	return buildAskRecord(ctx, name, req, nil, workdir, background)
}

// buildAskRecord constructs the dispatch record for req, reusing jobRec's identity when resuming a job.
func buildAskRecord(ctx context.Context, name string, req RunOptions, jobRec *Record, workdir string, background bool) (Record, error) {
	ctx = valuesContext(ctx, req.Values)
	var rec Record
	if jobRec != nil {
		rec = *jobRec
		rec.Request.Prompt = req.Prompt
	} else {
		rec = NewRecord(name, req, time.Now())
		rec.Role = string(dispatchRole(ctx, req.Prompt))
	}
	maxDepth := DefaultMaxDispatchDepth // a legacy job record carries no cap
	if rec.MaxDepth != nil {
		maxDepth = *rec.MaxDepth
	}
	if maxDepth > 0 && rec.Depth > maxDepth {
		return Record{}, &UsageError{Msg: fmt.Sprintf("dispatch depth %d exceeds cap %d (parent %s); "+
			"set %s (0 = no cap)", rec.Depth, maxDepth, rec.Parent, maxDispatchDepthEnv)}
	}
	if jobRec != nil {
		return rec, nil // same id: a job run continues its spawning record
	}
	rec, err := claimLimitedRecord(ctx, name, rec)
	if err != nil {
		return Record{}, err
	}
	rec.Tree, rec.Repo = recordTree(ctx, workdir, req.WorkDir)
	if req.Host == "" {
		rec.Cwd, _ = filepath.Abs(workdir) // "" is the process cwd
	}
	rec.Owner = inflight.SessionOwner()
	rec.Log = rec.LogPath()
	if !background {
		rec.PID = os.Getpid() // foreground run: alive while this process runs, lost only if it dies
		rec.stampProcessGroup()
	}
	return rec, nil
}

// recordTree is the git tree and repo for workdir, joining Prepare's prefetch when it ran for the same directory.
func recordTree(ctx context.Context, workdir, reqWorkdir string) (tree, repo string) {
	if join, ok := ctx.Value(treeKey{}).(func() (string, string)); ok && workdir == reqWorkdir {
		return join()
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	if bp := batchPrepOf(ctx); bp != nil {
		return bp.tree(ctx, workdir)
	}
	return lookupTreeAndRepo(ctx, workdir)
}
