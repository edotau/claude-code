package workflow

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// EventKind identifies one lifecycle event emitted by Engine.RunStream or Engine.RunLoopStream.
type EventKind string

const (
	EventStageStart        EventKind = "stage_start"
	EventStageComplete     EventKind = "stage_complete"
	EventStageDelta        EventKind = "stage_delta"
	EventToolCall          EventKind = "tool_call"
	EventToolResult        EventKind = "tool_result"
	EventIterationStart    EventKind = "iteration_start"
	EventIterationComplete EventKind = "iteration_complete"
	EventWorkflowDone      EventKind = "workflow_done"
)

// StreamEvent is one workflow progress observation emitted while stages execute.
type StreamEvent struct {
	Kind      EventKind         `json:"kind"`
	Workflow  string            `json:"workflow"`
	Stage     string            `json:"stage,omitempty"`
	Path      []string          `json:"path,omitempty"`
	Depth     int               `json:"depth,omitempty"`
	Iteration int               `json:"iteration,omitempty"`
	Status    status.WorkStatus `json:"status,omitempty"`
	ElapsedMS float64           `json:"elapsed_ms,omitempty"`
	Delta     string            `json:"delta,omitempty"`
	ToolName  string            `json:"tool_name,omitempty"`
	Output    any               `json:"output,omitempty"`
	Error     string            `json:"error,omitempty"`
	At        time.Time         `json:"at"`
}

// StreamOption customizes RunStream / RunLoopStream buffering, filtering, coalescing, and timeout.
type StreamOption func(*streamConfig)

type streamConfig struct {
	bufferSize    int
	flushInterval time.Duration
	textOnly      bool
	timeout       time.Duration
}

// WithBufferSize sets the event channel capacity (default 64).
func WithBufferSize(n int) StreamOption {
	return func(c *streamConfig) {
		if n > 0 {
			c.bufferSize = n
		}
	}
}

// WithFlushInterval coalesces consecutive text deltas for the same stage within d before emitting.
func WithFlushInterval(d time.Duration) StreamOption {
	return func(c *streamConfig) { c.flushInterval = d }
}

// WithTextOnly drops verbose payload fields and non-text tool events to minimize streaming allocations.
func WithTextOnly() StreamOption {
	return func(c *streamConfig) { c.textOnly = true }
}

// WithStreamTimeout bounds total streaming execution duration.
func WithStreamTimeout(d time.Duration) StreamOption {
	return func(c *streamConfig) { c.timeout = d }
}

func resolveStreamConfig(opts []StreamOption) streamConfig {
	cfg := streamConfig{bufferSize: 64}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Stream delivers live workflow progress events and the terminal RunReport.
type Stream struct {
	ch     <-chan StreamEvent
	done   <-chan struct{}
	cancel func()
	report RunReport
	err    error
}

// Chunks returns the stream of stage and workflow lifecycle events; it closes once execution finishes.
func (s *Stream) Chunks() <-chan StreamEvent { return s.ch }

// Wait blocks until the workflow finishes and returns its final RunReport and error.
// Safe even if the caller did not drain Chunks(): remaining buffered events are discarded cleanly.
func (s *Stream) Wait() (RunReport, error) {
	for {
		select {
		case <-s.done:
			return s.report, s.err
		case _, ok := <-s.ch:
			if !ok {
				<-s.done
				return s.report, s.err
			}
		}
	}
}

// Cancel stops the underlying workflow run.
func (s *Stream) Cancel() { s.cancel() }

// LoopStream delivers live progress events across RunLoop iterations and the terminal LoopReport.
type LoopStream struct {
	ch     <-chan StreamEvent
	done   <-chan struct{}
	cancel func()
	report LoopReport
	err    error
}

// Chunks returns the ordered stream of iteration, stage, and completion events.
func (s *LoopStream) Chunks() <-chan StreamEvent { return s.ch }

// Wait blocks until the loop finishes and returns its final LoopReport and error.
// Safe even if the caller did not drain Chunks(): remaining buffered events are discarded cleanly.
func (s *LoopStream) Wait() (LoopReport, error) {
	for {
		select {
		case <-s.done:
			return s.report, s.err
		case _, ok := <-s.ch:
			if !ok {
				<-s.done
				return s.report, s.err
			}
		}
	}
}

// Cancel stops the underlying loop execution.
func (s *LoopStream) Cancel() { s.cancel() }

// RunStream executes doc asynchronously, streaming stage events and guaranteeing terminal EventWorkflowDone.
func (e *Engine) RunStream(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor, opts ...StreamOption,
) *Stream {
	cfg := resolveStreamConfig(opts)
	runCtx, userCancel := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	s := &Stream{ch: ch, done: done, cancel: userCancel}
	sink := newStreamSink(ch, runCtx.Done(), cfg)
	eng := e.withStreamSink(sink)
	go func() {
		defer close(done)
		defer close(ch)
		defer userCancel()
		rep, err := eng.Run(runCtx, doc, vars, exec)
		s.report, s.err = rep, err
		sink.flush()
		doneEv := StreamEvent{
			Kind: EventWorkflowDone, Workflow: rep.Name, Status: rep.Status,
			ElapsedMS: rep.DurationMS, At: time.Now().UTC(),
		}
		if err != nil {
			doneEv.Error = err.Error()
		}
		sink.deliverTerminal(doneEv)
	}()
	return s
}

// RunLoopStream executes RunLoop asynchronously, streaming per-iteration and per-stage events.
func (e *Engine) RunLoopStream(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor,
	maxIter int, cond LoopCondition, opts ...StreamOption,
) *LoopStream {
	cfg := resolveStreamConfig(opts)
	runCtx, userCancel := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	s := &LoopStream{ch: ch, done: done, cancel: userCancel}
	sink := newStreamSink(ch, runCtx.Done(), cfg)
	eng := e.withStreamSink(sink)
	go func() {
		defer close(done)
		defer close(ch)
		defer userCancel()
		rep, err := eng.RunLoop(runCtx, doc, vars, exec, maxIter, cond)
		s.report, s.err = rep, err
		sink.flush()
		doneEv := StreamEvent{
			Kind: EventWorkflowDone, Workflow: rep.Last.Name, Iteration: rep.Iterations,
			Status: rep.Last.Status, At: time.Now().UTC(),
		}
		if err != nil {
			doneEv.Error = err.Error()
		}
		sink.deliverTerminal(doneEv)
	}()
	return s
}

func streamContext(ctx context.Context, timeout time.Duration) (context.Context, func()) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}

func (e *Engine) withStreamSink(sink *streamSink) Engine {
	eng := *e
	prev := eng.OnEvent
	eng.OnEvent = func(ev StreamEvent) {
		if prev != nil {
			prev(ev)
		}
		sink.push(ev)
	}
	return eng
}

type pendingDelta struct {
	base        StreamEvent
	buf         strings.Builder
	lastFlushed time.Time
}

type streamSink struct {
	deliverMu    sync.Mutex // serializes blocking flush/deliver calls; never acquired by bufferDelta
	mu           sync.Mutex
	ch           chan<- StreamEvent
	canceled     <-chan struct{}
	cfg          streamConfig
	flushing     int
	pending      map[string]*pendingDelta
	pendingOrder []string
}

func newStreamSink(ch chan<- StreamEvent, canceled <-chan struct{}, cfg streamConfig) *streamSink {
	return &streamSink{
		ch:       ch,
		canceled: canceled,
		cfg:      cfg,
		pending:  make(map[string]*pendingDelta),
	}
}

func (s *streamSink) push(ev StreamEvent) {
	if s.cfg.textOnly {
		if ev.Kind == EventToolCall || ev.Kind == EventToolResult {
			return
		}
		ev.Output = nil
	}
	if ev.Kind == EventStageDelta {
		s.bufferDelta(ev)
		return
	}
	// Tool call/result events may arrive from driver onMsg callbacks and must never block producers.
	if ev.Kind == EventToolCall || ev.Kind == EventToolResult {
		s.tryDeliverNonBlocking(ev)
		return
	}
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	s.flushLocked()
	s.deliverLocked(ev)
}

func (s *streamSink) tryDeliverNonBlocking(ev StreamEvent) {
	s.mu.Lock()
	if s.flushing == 0 && len(s.pendingOrder) > 0 {
		for len(s.pendingOrder) > 0 {
			prev := len(s.pendingOrder)
			s.tryFlushLocked(s.pendingOrder[0])
			if len(s.pendingOrder) == prev {
				break
			}
		}
	}
	s.mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
}

func deltaKey(ev StreamEvent) string {
	if len(ev.Path) == 0 {
		return ev.Stage
	}
	return ev.Stage + "\x00" + strings.Join(ev.Path, "\x00")
}

// bufferDelta coalesces text deltas losslessly and never blocks the producer when ch is full.
func (s *streamSink) bufferDelta(ev StreamEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var now time.Time
	if s.cfg.flushInterval > 0 {
		now = time.Now()
	}
	key := deltaKey(ev)
	p := s.pending[key]
	if p == nil {
		cp := ev
		cp.Delta = ""
		p = &pendingDelta{base: cp, lastFlushed: now}
		s.pending[key] = p
		s.pendingOrder = append(s.pendingOrder, key)
	}
	p.buf.WriteString(ev.Delta)
	if s.cfg.flushInterval > 0 && now.Sub(p.lastFlushed) < s.cfg.flushInterval {
		return
	}
	s.tryFlushLocked(key)
}

func (s *streamSink) tryFlushLocked(key string) {
	if s.flushing > 0 {
		// Keep deltas coalesced while flushLocked is draining so new chunks never overtake earlier ones.
		return
	}
	p := s.pending[key]
	if p == nil {
		return
	}
	ev := p.base
	ev.Delta = p.buf.String()
	select {
	case s.ch <- ev:
		delete(s.pending, key)
		if len(s.pendingOrder) == 1 && s.pendingOrder[0] == key {
			s.pendingOrder = s.pendingOrder[:0]
		} else if idx := slices.Index(s.pendingOrder, key); idx >= 0 {
			s.pendingOrder = slices.Delete(s.pendingOrder, idx, idx+1)
		}
	default:
		// Channel is full: retain coalesced text in p.buf without resetting lastFlushed.
	}
}

func (s *streamSink) takeAllPendingLocked() []StreamEvent {
	if len(s.pendingOrder) == 0 {
		return nil
	}
	out := make([]StreamEvent, 0, len(s.pendingOrder))
	for _, key := range s.pendingOrder {
		if p := s.pending[key]; p != nil {
			ev := p.base
			ev.Delta = p.buf.String()
			out = append(out, ev)
		}
	}
	clear(s.pending)
	s.pendingOrder = s.pendingOrder[:0]
	return out
}

func (s *streamSink) flush() {
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	s.flushLocked()
}

func (s *streamSink) flushLocked() {
	s.mu.Lock()
	evs := s.takeAllPendingLocked()
	if len(evs) == 0 {
		s.mu.Unlock()
		return
	}
	s.flushing++
	s.mu.Unlock()
	for _, ev := range evs {
		s.deliverLocked(ev)
	}
	s.mu.Lock()
	s.flushing--
	s.mu.Unlock()
}

// deliverTerminal tries a non-blocking send first so Cancel()/timeout still emits workflow_done when room exists.
func (s *streamSink) deliverTerminal(ev StreamEvent) {
	s.deliverMu.Lock()
	defer s.deliverMu.Unlock()
	select {
	case s.ch <- ev:
		return
	default:
	}
	s.deliverLocked(ev)
}

func (s *streamSink) deliverLocked(ev StreamEvent) {
	select {
	case s.ch <- ev:
	case <-s.canceled:
	}
}

func (r *execution) emit(ev StreamEvent) {
	if r.engine.OnEvent == nil {
		return
	}
	ev.Workflow = r.doc.Name
	if len(ev.Path) == 0 && len(r.path) > 0 {
		ev.Path = slices.Clone(r.path)
	}
	if ev.Depth == 0 && r.depth > 0 {
		ev.Depth = r.depth
	}
	if ev.Iteration == 0 && r.iteration > 0 {
		ev.Iteration = r.iteration
	}
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	r.engine.OnEvent(ev)
}
