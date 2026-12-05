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
	runCtx, userCancel, canceled := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	s := &Stream{ch: ch, done: done, cancel: userCancel}
	sink := newStreamSink(ch, canceled, cfg)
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
		sink.sendTerminal(doneEv)
	}()
	return s
}

// RunLoopStream executes RunLoop asynchronously, streaming per-iteration and per-stage events.
func (e *Engine) RunLoopStream(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor,
	maxIter int, cond LoopCondition, opts ...StreamOption,
) *LoopStream {
	cfg := resolveStreamConfig(opts)
	runCtx, userCancel, canceled := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	s := &LoopStream{ch: ch, done: done, cancel: userCancel}
	sink := newStreamSink(ch, canceled, cfg)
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
		sink.sendTerminal(doneEv)
	}()
	return s
}

func streamContext(ctx context.Context, timeout time.Duration) (context.Context, func(), <-chan struct{}) {
	var runCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	canceled := make(chan struct{})
	var once sync.Once
	stop := func() {
		once.Do(func() { close(canceled) })
		cancel()
	}
	return runCtx, stop, canceled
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

type streamSink struct {
	mu          sync.Mutex
	ch          chan<- StreamEvent
	canceled    <-chan struct{}
	cfg         streamConfig
	pending     *StreamEvent
	pendingBuf  strings.Builder
	lastFlushed time.Time
}

func newStreamSink(ch chan<- StreamEvent, canceled <-chan struct{}, cfg streamConfig) *streamSink {
	return &streamSink{ch: ch, canceled: canceled, cfg: cfg}
}

func (s *streamSink) push(ev StreamEvent) {
	if s.cfg.textOnly {
		if ev.Kind == EventToolCall || ev.Kind == EventToolResult {
			return
		}
		ev.Output = nil
	}
	if ev.Kind == EventStageDelta && s.cfg.flushInterval > 0 {
		s.bufferDelta(ev)
		return
	}
	s.flush()
	s.deliver(ev)
}

func (s *streamSink) bufferDelta(ev StreamEvent) {
	s.mu.Lock()
	now := time.Now()
	if s.pending != nil && (s.pending.Stage != ev.Stage || !slices.Equal(s.pending.Path, ev.Path)) {
		flushed := s.takePendingLocked()
		s.mu.Unlock()
		s.deliver(flushed)
		s.mu.Lock()
	}
	if s.pending == nil {
		cp := ev
		cp.Delta = ""
		s.pending = &cp
		s.lastFlushed = now
	}
	s.pendingBuf.WriteString(ev.Delta)
	if now.Sub(s.lastFlushed) >= s.cfg.flushInterval {
		flushed := s.takePendingLocked()
		s.mu.Unlock()
		s.deliver(flushed)
		return
	}
	s.mu.Unlock()
}

func (s *streamSink) takePendingLocked() StreamEvent {
	ev := *s.pending
	ev.Delta = s.pendingBuf.String()
	s.pending = nil
	s.pendingBuf.Reset()
	s.lastFlushed = time.Now()
	return ev
}

func (s *streamSink) flush() {
	s.mu.Lock()
	if s.pending == nil {
		s.mu.Unlock()
		return
	}
	ev := s.takePendingLocked()
	s.mu.Unlock()
	s.deliver(ev)
}

func (s *streamSink) deliver(ev StreamEvent) {
	select {
	case s.ch <- ev:
	case <-s.canceled:
	}
}

func (s *streamSink) sendTerminal(ev StreamEvent) {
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
