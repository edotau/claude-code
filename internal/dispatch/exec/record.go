package exec

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// gitWait bounds the end-of-dispatch git status so a canceled caller still gets its changed list.
const gitWait = 10 * time.Second

// MaxRecordAnswerBytes caps the terminal answer in <id>.json so tree.Reader stays fast across thousands of files.
var MaxRecordAnswerBytes = 32 << 10

// DetachedEnv marks a dispatch child launched under the proxy daemon's DetachedManager.
const DetachedEnv = "CLAUDE_CODE_DETACHED"

func baseRecord(spec subagents.LaunchSpec, first route.Resolved, start time.Time, scrub *redact.Scrubber) (subagents.Dispatch, error) {
	rec := subagents.Dispatch{
		Schema: RecordSchema, ID: spec.Trace.Dispatch, Trace: spec.Trace, Time: start,
		Status: status.DispatchRunning, Route: first, Budget: spec.Budget, Abilities: spec.Abilities,
		AgentType: cmp.Or(spec.AgentType, string(first.Agent)),
		Role:      spec.Role, SessionID: spec.SessionID, CWD: spec.Workdir, Harness: paths.BuildStamp, Live: spec.Live,
		Owner: spec.Owner, Detached: envValue(spec.Env, DetachedEnv) == "1", Description: describeTask(spec.Prompt, scrub),
	}
	if names := envNames(spec.Env); len(names) > 0 {
		rec.Launch = &subagents.LaunchReceipt{EnvNames: names}
	}
	// The record names this supervisor, its only writer: once it is dead no terminal write can race the reaper.
	rec.PID = os.Getpid()
	token, err := proc.StartTime(rec.PID)
	rec.PIDStart = token
	return rec, err
}

// headTimeout bounds the rev-parse that stamps Head; a slow or missing repository leaves Head empty.
const headTimeout = 2 * time.Second

// workdirHead is dir's git HEAD, "" outside a repository; a failure here never fails the dispatch.
func workdirHead(ctx context.Context, dir string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, headTimeout)
	defer cancel()
	head, err := gitx.RevParse(ctx, dir, "HEAD")
	if err != nil {
		return ""
	}
	return head
}

// descriptionRunes bounds the label a view shows for a dispatch; the full prompt never enters the record.
const descriptionRunes = 96

// defaultTaskScrubber caches the built-in pattern scrubber so describeTask avoids rebuilding it per dispatch.
var defaultTaskScrubber = redact.NewScrubber()

// describeTask is the prompt's first non-blank line, masked by the run's own scrubber plus the built-in patterns.
func describeTask(prompt string, scrub *redact.Scrubber) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if scrub != nil {
			line = scrub.String(line)
		}
		line = defaultTaskScrubber.String(line)
		if runes := []rune(line); len(runes) > descriptionRunes {
			return string(runes[:descriptionRunes-1]) + "…"
		}
		return line
	}
	return ""
}

// envNames keeps only the names of KEY=VALUE pairs; values never reach a record.
func envNames(env []string) []string {
	names := make([]string, 0, len(env))
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok && name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// save writes the record atomically so readers never see a torn file.
func (r *dispatchRun) save() {
	data, err := json.MarshalIndent(r.rec, "", "  ")
	if err != nil {
		r.collect(fmt.Errorf("exec: encode record: %w", err))
		return
	}
	r.collect(fsx.WriteAtomicNoSync(r.sup.RecordPath(r.rec.ID), data, 0o600))
}

// markStarted rewrites the running record with the hop that started and, for a serve run, its lease path.
func (r *dispatchRun) markStarted(hop route.Resolved, h subagents.SessionHandle) {
	var nextServe *servers.Lease
	if l, ok := h.(interface{ ServeLease() (servers.Lease, bool) }); ok {
		lease, _ := l.ServeLease() // the flag says warm; a cold lease is recorded too, with path "cold"
		nextServe = &lease
	}
	if r.rec.Route == hop && sameServeLease(r.rec.Serve, nextServe) {
		return // initial save already recorded this exact hop and lease
	}
	r.rec.Route, r.rec.Serve = hop, nextServe
	r.save()
}

func sameServeLease(a, b *servers.Lease) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// saveUsage flushes live running token totals at most once per second so dashboards see progress in flight.
func (r *dispatchRun) saveUsage(u meter.Usage, now time.Time) {
	r.rec.Usage = u
	if !r.lastUsageSave.IsZero() && now.Sub(r.lastUsageSave) < time.Second {
		return
	}
	r.lastUsageSave = now
	r.save()
}

// appendEvent buffers or flushes one envelope line as it arrives, then hands it to the sink.
func (r *dispatchRun) appendEvent(m subagents.StreamMsg) {
	if r.scrub != nil {
		m = r.maskMsg(m)
	}
	env := event.StreamEnvelope{Schema: event.StreamSchema, Trace: r.spec.Trace, StreamMsg: m}
	line, err := json.Marshal(env)
	if err != nil {
		r.collect(fmt.Errorf("exec: encode event: %w", err))
		return
	}
	immediate := r.sup.sink != nil || (m.Kind != subagents.StreamText && m.Kind != subagents.StreamThinking)
	r.writeEventLine(immediate, append(line, '\n'))
	if r.sup.sink != nil {
		r.sup.sink(env)
	}
}

func (r *dispatchRun) writeEventLine(immediate bool, line []byte) {
	if r.logBuf == nil {
		if _, err := r.log.Write(line); err != nil {
			r.collect(fmt.Errorf("exec: append event: %w", err))
		}
		return
	}
	if _, err := r.logBuf.Write(line); err != nil {
		r.collect(fmt.Errorf("exec: append event: %w", err))
		return
	}
	now := time.Now()
	if immediate || now.Sub(r.lastFlush) >= 100*time.Millisecond {
		r.lastFlush = now
		r.flushLog()
	}
}

func (r *dispatchRun) flushLog() {
	if r.logBuf == nil || r.logBuf.Buffered() == 0 {
		return
	}
	if err := r.logBuf.Flush(); err != nil {
		r.collect(fmt.Errorf("exec: flush events: %w", err))
	}
}

// classify settles a hop's status; a cutoff or cancel overrides whatever the driver reported.
func (r *dispatchRun) classify(out *hopOutcome, st *stream, comp subagents.Completion, waitErr error, end stopCause) {
	out.comp, out.usage, out.session, out.limit = comp, comp.Usage, st.session, comp.Limit
	out.firstTokenMS = cmp.Or(st.firstTokenMS, comp.FirstTokenMS)
	if out.usage.IsZero() {
		out.usage = st.usage
	}
	t := &out.try
	switch {
	case end.canceled:
		t.Status, t.ErrorKind, t.Error = status.DispatchCanceled, status.ErrCanceled, "canceled by the caller"
	case end.budget != "":
		hit := limitHit(r.spec.Budget, r.rec.Time, end.budget, st.lastAt)
		out.limit = &hit
		t.Status, t.ErrorKind, t.Error = status.DispatchFailed, status.ErrTimeout, hit.Reason
	case waitErr != nil && !comp.Status.Terminal():
		t.Status, t.ErrorKind, t.Error = status.DispatchFailed, kindOf(waitErr, orFatal(comp.ErrorKind)), waitErr.Error()
	default:
		t.Status, t.ErrorKind, t.Error = driverStatus(comp), comp.ErrorKind, comp.Error
	}
	t.ErrorKind = transientByText(t.ErrorKind, t.Error)
	if waitErr != nil && end.stopped() {
		t.Error += "; wait: " + waitErr.Error()
	}
	r.salvage(out, st)
}

// driverStatus trusts a terminal status from the driver and otherwise derives one from its error kind.
func driverStatus(comp subagents.Completion) status.DispatchStatus {
	switch {
	case comp.Status.Terminal():
		return comp.Status
	case comp.ErrorKind != "":
		return status.DispatchFailed
	}
	return status.DispatchOK
}

// salvage sets the answer on success and keeps streamed text and thinking as partial output otherwise.
func (r *dispatchRun) salvage(out *hopOutcome, st *stream) {
	comp := out.comp
	out.answer = comp.Answer
	if out.answer == "" {
		out.answer = st.text.String()
	}
	if out.try.Status != status.DispatchOK {
		out.answer, out.partial = "", st.all.String()
		if out.partial == "" {
			out.partial = comp.PartialOutput
		}
	}
}

// transientMarks are the gateway and transport failures a vendor CLI reports only in its exit text.
var transientMarks = []string{
	"bad gateway", "service unavailable", "http 502", "http 503", "status 502", "status 503",
	"transient: transport", "connection reset", "unexpected eof",
}

// transientByText relabels a fatal failure whose text names a gateway or transport error, so it keeps its retry
// (owner, 2026-12-13, D2): drivers label any non-zero CLI exit fatal, a 502 included.
func transientByText(k status.ErrorKind, text string) status.ErrorKind {
	if k != status.ErrFatal {
		return k
	}
	low := strings.ToLower(text)
	for _, m := range transientMarks {
		if strings.Contains(low, m) {
			return status.ErrTransient
		}
	}
	return k
}

func orFatal(k status.ErrorKind) status.ErrorKind {
	if k == "" {
		return status.ErrFatal
	}
	return k
}

// limitHit measures in milliseconds because sub-second stall and idle budgets would read as zero seconds.
func limitHit(spec meter.BudgetSpec, start time.Time, b meter.Budget, last time.Time) meter.LimitHit {
	now := time.Now()
	limit, since, reason := spec.Deadline, start, "wall-clock deadline reached"
	switch b {
	case meter.BudgetStall:
		limit, since, reason = spec.Stall, last, "no output before the stall budget"
	case meter.BudgetIdle:
		limit, since, reason = spec.Idle, last, "silent after output for the idle budget"
	}
	return meter.LimitHit{
		Budget: b, Limit: limit.Milliseconds(), Observed: now.Sub(since).Milliseconds(),
		Unit: "milliseconds", Reason: reason, At: now,
	}
}

// finish writes the terminal record and builds the completion, including children still running.
func (r *dispatchRun) finish(ctx context.Context, out hopOutcome, tries []HopTry, start time.Time) Result {
	rec := r.rec
	// Salvage text is masked whole here, so a secret split across streamed deltas is caught in answer and partial.
	tries = r.maskTries(tries)
	out.try.Error, out.partial, out.answer = r.maskText(out.try.Error), r.maskText(out.partial), r.maskText(out.answer)
	t := out.try
	rec.Route, rec.Status, rec.ErrorKind, rec.Error = t.Route, t.Status, t.ErrorKind, t.Error
	rec.FailKind, rec.Limit, rec.Usage = failKind(t.Status, t.ErrorKind), out.limit, out.usage
	if len(tries) > 1 { // the record holds what every try used; the answering try's own totals stay beside it
		rec.Usage, rec.Answered = meter.Usage{}, out.usage
		for _, try := range tries {
			rec.Usage = rec.Usage.Add(try.Usage)
		}
	}
	rec.Answer, rec.AnswerTruncated = clipAnswer(out.answer, MaxRecordAnswerBytes)
	rec.PartialOutput, rec.DurationMS = out.partial, time.Since(start).Milliseconds()
	if out.firstTokenMS > 0 {
		rec.FirstTokenMS = min(out.firstTokenMS, max(int64(1), rec.DurationMS))
	}
	if out.session != "" {
		rec.SessionID = out.session
	} else if rec.SessionID = r.spec.SessionID; rec.SessionID != "" { // the launch's id; a live one was another hop's
		r.recordSession(rec.SessionID, t.N)
	}
	rec.Plan = hopPlan(tries, start)
	rec.Evidence.Terminal = out.comp.Evidence.Terminal
	r.captureWorkspace(ctx, &rec, out.answer)
	r.formatTouched(ctx, rec.Route, rec.Changed)
	r.flushLog()
	r.rec = rec
	r.save()
	c := out.comp
	c.Evidence = rec.Evidence
	c.Trace, c.Status, c.ErrorKind, c.Error, c.Route = rec.Trace, rec.Status, rec.ErrorKind, rec.Error, rec.Route
	c.Budget, c.Limit, c.Usage, c.Abilities = rec.Budget, rec.Limit, rec.Usage, rec.Abilities
	c.PartialOutput, c.Answer, c.Changed, c.At = rec.PartialOutput, out.answer, rec.Changed, time.Now()
	c.Structured, c.Handback = out.structured, out.handback
	r.correctReport(ctx, &c)
	c.SessionID, c.FirstTokenMS, c.ChildrenRunning = rec.SessionID, rec.FirstTokenMS, r.childrenRunning()
	return Result{Record: rec, Completion: c, Hop: t.N, Tries: tries}
}

func (r *dispatchRun) captureWorkspace(ctx context.Context, rec *subagents.Dispatch, answer string) {
	if r.dirtySnap.Root == "" {
		rec.Changed = r.changed(ctx)
		return
	}
	after := analyze.SnapshotDirty(context.WithoutCancel(ctx), r.dirtySnap.Root)
	rec.Evidence.Workspace, rec.Evidence.Delta = r.dirtySnap.Delta(after)
	rec.Evidence.NoEdit = r.spec.ExpectEdit && rec.Status == status.DispatchOK && rec.Evidence.Workspace == "unchanged"
	rec.Evidence.SilentNoOp = rec.Status == status.DispatchOK && strings.TrimSpace(answer) == "" && rec.Evidence.Workspace == "unchanged"
	if r.spec.ReadOnly && rec.Evidence.Workspace != "unknown" {
		violated := rec.Evidence.Workspace == "changed"
		rec.Evidence.ReadOnlyViolation = &violated
		if violated && rec.Status == status.DispatchOK {
			rec.Status, rec.ErrorKind = status.DispatchFailed, status.ErrFatal
			rec.Error = "read-only dispatch changed the workdir: " + strings.Join(rec.Evidence.Delta, ", ")
		}
	}
	if rec.Evidence.Workspace == "unknown" {
		rec.Changed = r.changed(ctx)
		return
	}
	rec.Changed = rec.Evidence.Delta
}

// clipAnswer keeps at most limit bytes on a UTF-8 rune boundary; non-positive limit stores the full answer.
func clipAnswer(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i], true
}

func failKind(s status.DispatchStatus, k status.ErrorKind) status.FailKind {
	switch {
	case s == status.DispatchCanceled:
		return status.FailCanceled
	case s == status.DispatchFailed && retryable(k):
		return status.FailAvailability
	}
	return ""
}

// hopPlan records every hop tried, in order, with how it ended; untried hops are not listed.
func hopPlan(tries []HopTry, at time.Time) *route.RoutePlan {
	hops := make([]route.Hop, len(tries))
	for i, t := range tries {
		reason := string(t.Status)
		if !t.Started {
			reason = "not started"
		}
		if t.ErrorKind != "" {
			reason += ": " + string(t.ErrorKind)
		}
		if snippet := errorSnippet(t.Error, 160); snippet != "" {
			reason += " — " + snippet
		}
		hops[i] = route.Hop{N: t.N, Route: t.Route, Reason: reason}
	}
	return &route.RoutePlan{Schema: 1, Hops: hops, DecidedAt: at}
}

func errorSnippet(s string, maxRunes int) string {
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if runes := []rune(line); len(runes) > maxRunes {
			return string(runes[:maxRunes-1]) + "…"
		}
		return line
	}
	return ""
}

// changed lists paths from git status in the workdir; a workdir outside a git tree has no list.
func (r *dispatchRun) changed(ctx context.Context) []string {
	if r.spec.Workdir == "" {
		return nil
	}
	root := r.dirtySnap.Root
	if root == "" {
		var err error
		if root, err = paths.RepoRoot(r.spec.Workdir); err != nil || root == "" {
			return nil // not a git tree is a normal workdir, not a record error
		}
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitWait)
	defer cancel()
	entries, err := proc.GitNUL(gctx, root, "--no-optional-locks", "status", "--porcelain", "-z")
	if err != nil {
		r.collect(fmt.Errorf("exec: changed files: %w", err))
		return nil
	}
	var files []string
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		files = append(files, e[3:])
		if e[0] == 'R' || e[0] == 'C' {
			i++ // -z puts a rename's source path in the next entry
		}
	}
	return files
}

var runningStatusBytes = []byte(status.DispatchRunning)

// childrenRunning lists records in the directory whose trace names this dispatch as parent and that still run.
func (r *dispatchRun) childrenRunning() []ids.DispatchID {
	entries, err := os.ReadDir(r.sup.dir)
	if err != nil {
		r.collect(fmt.Errorf("exec: scan children: %w", err))
		return nil
	}
	selfName := string(r.rec.ID) + ".json"
	parentBytes := []byte(r.rec.ID)
	cutoff := r.rec.Time.Add(-time.Minute)
	var kids []ids.DispatchID
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || name == selfName || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.sup.dir, name))
		if err != nil {
			r.collect(fmt.Errorf("exec: read child record %s: %w", name, err))
			continue
		}
		if !bytes.Contains(data, parentBytes) || !bytes.Contains(data, runningStatusBytes) {
			continue
		}
		var d struct {
			ID     ids.DispatchID        `json:"id"`
			Trace  subagents.Trace       `json:"trace"`
			Status status.DispatchStatus `json:"status"`
		}
		if err := json.Unmarshal(data, &d); err != nil {
			r.collect(fmt.Errorf("exec: read child record %s: %w", name, err))
			continue
		}
		if d.Trace.Parent == r.rec.ID && d.Status == status.DispatchRunning {
			kids = append(kids, d.ID)
		}
	}
	return kids
}
