package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// kinded is the optional error method a driver uses to type a Start or Wait failure.
type kinded interface{ Kind() status.ErrorKind }

// stream accumulates what one hop streamed; all keeps text and thinking in arrival order for salvage.
type stream struct {
	all, text    strings.Builder
	usage        meter.Usage
	session      string
	seen         bool
	sawError     bool
	startedAt    time.Time
	firstTokenMS int64
	lastAt       time.Time
}

// hopOutcome is one hop's settled result.
type hopOutcome struct {
	try          HopTry
	comp         subagents.Completion
	limit        *meter.LimitHit
	partial      string
	answer       string
	structured   json.RawMessage
	handback     *subagents.Handback
	usage        meter.Usage
	session      string
	firstTokenMS int64
}

func kindOf(err error, fallback status.ErrorKind) status.ErrorKind {
	var k kinded
	if errors.As(err, &k) && k.Kind().IsValid() {
		return k.Kind()
	}
	return fallback
}

// turnKeeper is a live handle whose process outlasts a turn, so a finished turn is read without waiting for its exit.
type turnKeeper interface {
	Turn() (subagents.Completion, bool)
}

// hop starts one route's driver and supervises it to a settled outcome.
func (r *dispatchRun) hop(ctx context.Context, n int, hop route.Resolved) hopOutcome {
	r.rec.Evidence = subagents.ExecutionEvidence{Schema: 1, Workspace: "unknown", ToolsRequested: r.spec.Tools, ReadOnly: r.spec.ReadOnly}
	out := hopOutcome{try: HopTry{N: n, Route: hop, Status: status.DispatchFailed}}
	hctx, cancel := context.WithCancel(ctx)
	held := false
	defer func() {
		if !held {
			cancel()
		}
	}()
	spec, h, hopStart, ok := r.startHop(hctx, hop, n, &out)
	if !ok {
		r.logHopFailure(out.try, false)
		return out
	}
	out.try.Started = true
	r.markStarted(spec.Route, h)
	st := stream{startedAt: hopStart, lastAt: time.Now()}
	end := r.watch(ctx, h, &st)
	if ctx.Err() != nil && !end.stopped() {
		end.canceled = true
	}
	comp, waitErr := r.settle(ctx, h, &st, end.stopped())
	if r.sup.holder != nil && ctx.Err() == nil && waitErr == nil && comp.Status == status.DispatchOK {
		var holdErr error
		held, holdErr = r.sup.holder(r.spec.Trace, h)
		r.collect(holdErr)
	}
	if !held {
		r.collect(h.Close())
	}
	r.classify(&out, &st, comp, waitErr, end)
	r.logHopFailure(out.try, st.sawError)
	r.recordSession(out.session, out.try.N)
	return out
}

// turn runs one more try on hop with set applied to the spec, records it with its usage, and restores the spec.
func (r *dispatchRun) turn(
	ctx context.Context, tries []HopTry, hop route.Resolved, set func(*subagents.LaunchSpec),
) (hopOutcome, []HopTry) {
	if set != nil {
		spec := r.spec
		defer func() { r.spec = spec }()
		set(&r.spec)
	}
	out := r.hop(ctx, len(tries)+1, hop)
	out.try.Usage = out.usage
	return out, append(tries, out.try)
}

func (r *dispatchRun) startHop(
	ctx context.Context, hop route.Resolved, n int, out *hopOutcome,
) (subagents.LaunchSpec, subagents.SessionHandle, time.Time, bool) {
	drv, ok := r.sup.drivers.Lookup(hop.Agent, hop.Runner)
	if !ok {
		out.try.ErrorKind = status.ErrUsage
		out.try.Error = fmt.Sprintf("no driver for agent %q runner %q", hop.Agent, hop.Runner)
		return subagents.LaunchSpec{}, nil, time.Time{}, false
	}
	spec := r.spec
	r.thought = ""
	if r.schemaInPrompt || hop.Runner == route.RunnerHTTP {
		spec = withSchemaInPrompt(spec)
	}
	spec.Route, spec.Try = hop, n
	if !r.wrappingUp {
		spec.Budget.Deadline *= deadlineStretch
	}
	if r.sup.prepare != nil {
		prepared, err := r.sup.prepare(ctx, spec)
		if err != nil {
			out.try.ErrorKind, out.try.Error = kindOf(err, status.ErrAuth), err.Error()
			return subagents.LaunchSpec{}, nil, time.Time{}, false
		}
		spec = prepared
		out.try.Route = spec.Route
		r.scrub = scrubberFor(spec.Env, r.scrub)
	}
	hopStart := time.Now()
	h, err := drv.Start(ctx, spec)
	if err != nil {
		out.try.ErrorKind, out.try.Error = kindOf(err, status.ErrTransient), err.Error()
		return subagents.LaunchSpec{}, nil, time.Time{}, false
	}
	return spec, h, hopStart, true
}

// logHopFailure writes one StreamError event when a hop failed without streaming an error line.
func (r *dispatchRun) logHopFailure(try HopTry, sawError bool) {
	if try.Status != status.DispatchFailed || sawError || strings.TrimSpace(try.Error) == "" {
		return
	}
	label := hopLabel(try.Route)
	r.appendEvent(subagents.StreamMsg{
		Timestamp: time.Now(),
		Kind:      subagents.StreamError,
		Text:      fmt.Sprintf("try %d (%s) %s: %s", try.N, label, try.ErrorKind, try.Error),
	})
}

func hopLabel(rt route.Resolved) string {
	who := string(rt.Provider)
	if rt.Profile != "" {
		who += "·" + string(rt.Profile)
	}
	if who == "" {
		who = string(rt.Agent)
	}
	model := rt.DisplayModel()
	if model == "" {
		return who
	}
	return strings.TrimSpace(who + " " + model)
}

// stopCause says why the event pump ended; the zero value is a stream that closed by itself.
type stopCause struct {
	budget   meter.Budget
	canceled bool
}

func (c stopCause) stopped() bool { return c.canceled || c.budget != "" }

// watch pumps events until the stream closes, a watchdog fires, or ctx ends.
func (r *dispatchRun) watch(ctx context.Context, h subagents.SessionHandle, st *stream) stopCause {
	b := r.spec.Budget
	var quiet, flush silence
	defer quiet.stop()
	defer flush.stop()
	defer r.flushLog()
	quiet.arm(b.Stall)
	var deadline silence
	defer deadline.stop()
	if !r.deadline.IsZero() {
		deadline.arm(max(time.Until(r.deadline), time.Nanosecond))
	}
	events := h.Events()
	for {
		select {
		case m, ok := <-events:
			if !ok {
				return stopCause{}
			}
			r.onWatchEvent(m, st, b.Idle, &quiet, &flush)
			if _, keeps := h.(turnKeeper); keeps && r.spec.Live && m.Kind == subagents.StreamDone {
				return stopCause{}
			}
		case <-flush.c:
			flush.c = nil
			r.lastFlush = time.Now()
			r.flushLog()
		case <-quiet.c:
			if st.seen && r.rec.Evidence.ActiveTools > 0 {
				quiet.arm(b.Idle)
				continue
			}
			if st.seen {
				return stopCause{budget: meter.BudgetIdle}
			}
			return stopCause{budget: meter.BudgetStall}
		case <-deadline.c:
			more := r.moreTime()
			if more <= 0 {
				return stopCause{budget: meter.BudgetDeadline}
			}
			deadline.arm(more)
		case <-ctx.Done():
			return stopCause{canceled: true}
		}
	}
}

func (r *dispatchRun) onWatchEvent(m subagents.StreamMsg, st *stream, idle time.Duration, quiet, flush *silence) {
	first := !st.seen
	r.take(m, st)
	if r.logBuf != nil && r.logBuf.Buffered() > 0 {
		flush.arm(100 * time.Millisecond)
	} else {
		flush.stop()
	}
	if first || m.Kind != subagents.StreamStatus {
		quiet.arm(idle)
	}
}

// silence is the stall-then-idle timer; one timer is reused so a reset costs no allocation.
type silence struct {
	t *time.Timer
	c <-chan time.Time
}

// arm restarts the timer for d; d <= 0 turns it off.
func (s *silence) arm(d time.Duration) {
	switch {
	case d <= 0:
		s.stop()
		s.c = nil
	case s.t == nil:
		s.t = time.NewTimer(d)
		s.c = s.t.C
	default:
		s.t.Reset(d)
		s.c = s.t.C
	}
}

func (s *silence) stop() {
	if s.t != nil {
		s.t.Stop()
	}
}

func (r *dispatchRun) observeProgress(m subagents.StreamMsg) {
	r.rec.Evidence.LastActivity = m.Timestamp
	switch m.Kind {
	case subagents.StreamToolUse:
		r.rec.Evidence.ToolsObserved = true
		r.ranCommand = r.ranCommand || mayRunCommand(m.ToolName)
		r.thought = ""
		r.rec.Evidence.ActiveTools++
		r.rec.Evidence.LastProgress = m.Timestamp
	case subagents.StreamToolResult:
		r.rec.Evidence.ToolsObserved = true
		r.rec.Evidence.ActiveTools = max(0, r.rec.Evidence.ActiveTools-1)
		r.rec.Evidence.LastProgress = m.Timestamp
	case subagents.StreamText:
		if m.Text != "" {
			r.rec.Evidence.LastProgress = m.Timestamp
		}
	case subagents.StreamThinking:
		if r.thought += m.Text; len(r.thought) > 4*thoughtTail {
			r.thought = r.thought[len(r.thought)-2*thoughtTail:]
		}
	}
}

// take appends one event to the log and sink and folds it into the hop's stream.
func (r *dispatchRun) take(m subagents.StreamMsg, st *stream) {
	if m.Timestamp.IsZero() {
		m.Timestamp = time.Now()
	}
	st.seen, st.lastAt = true, m.Timestamp
	r.observeProgress(m)
	if st.firstTokenMS == 0 && !st.startedAt.IsZero() && isFirstTokenMsg(m) {
		st.firstTokenMS = max(int64(1), m.Timestamp.Sub(st.startedAt).Milliseconds())
	}
	switch m.Kind {
	case subagents.StreamText:
		st.text.WriteString(m.Text)
		st.all.WriteString(m.Text)
	case subagents.StreamThinking:
		st.all.WriteString(m.Text)
	case subagents.StreamError:
		if strings.TrimSpace(m.Text) != "" {
			st.sawError = true
		}
	}
	if m.Usage != nil {
		st.usage = st.usage.Add(*m.Usage)
		r.saveUsage(st.usage, m.Timestamp)
	} else if m.Kind == subagents.StreamToolUse && r.rec.Evidence.ActiveTools == 1 ||
		m.Timestamp.Sub(r.lastProgressSave) >= time.Second && m.Timestamp.Sub(r.lastUsageSave) >= time.Second {
		r.lastProgressSave = m.Timestamp
		r.save()
	}
	if m.SessionID != "" {
		if st.session == "" && r.rec.SessionID != m.SessionID {
			r.rec.SessionID = m.SessionID
			r.save()
		}
		st.session = m.SessionID
	}
	r.appendEvent(m)
}

func isFirstTokenMsg(m subagents.StreamMsg) bool {
	switch m.Kind {
	case subagents.StreamText, subagents.StreamThinking:
		return m.Text != ""
	case subagents.StreamToolUse:
		return true
	}
	return false
}

// settle cancels the session after a cutoff, drains what is still in flight, and waits for the completion.
func (r *dispatchRun) settle(ctx context.Context, h subagents.SessionHandle, st *stream, stop bool) (subagents.Completion, error) {
	base := context.WithoutCancel(ctx)
	if keeper, ok := h.(turnKeeper); ok && r.spec.Live && !stop {
		if comp, done := keeper.Turn(); done {
			return comp, nil
		}
	}
	if !stop {
		wctx, cancel := r.waitContext(ctx)
		defer cancel()
		return h.Wait(wctx)
	}
	gctx, cancel := context.WithTimeout(base, r.sup.grace)
	defer cancel()
	r.collect(h.Cancel(gctx, status.CancelCanceling))
	events := h.Events()
	for drained := false; !drained; {
		select {
		case m, ok := <-events:
			if ok {
				r.take(m, st)
			}
			drained = !ok
		case <-gctx.Done():
			drained = true
		}
	}
	return h.Wait(gctx)
}

// waitContext bounds a normal Wait by the dispatch deadline, if any, and the caller's context.
func (r *dispatchRun) waitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, r.deadline.Add(r.sup.grace))
}
