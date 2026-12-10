package workflow

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// EventKind identifies one lifecycle event emitted by Engine.RunStream.
type EventKind string

const (
	EventStageStart        EventKind = "stage_start"
	EventStageComplete     EventKind = "stage_complete"
	EventStageDelta        EventKind = "stage_delta"
	EventStageThinking     EventKind = "stage_thinking"
	EventStageUsage        EventKind = "stage_usage"
	EventStageStatus       EventKind = "stage_status"
	EventStageError        EventKind = "stage_error"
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
	AgentType string            `json:"agent_type,omitempty"`
	Runner    string            `json:"runner,omitempty"`
	Model     string            `json:"model,omitempty"`
	Path      []string          `json:"path,omitempty"`
	Depth     int               `json:"depth,omitempty"`
	Iteration int               `json:"iteration,omitempty"`
	Status    status.WorkStatus `json:"status,omitempty"`
	ElapsedMS float64           `json:"elapsed_ms,omitempty"`
	Delta     string            `json:"delta,omitempty"`
	ToolName  string            `json:"tool_name,omitempty"`
	Usage     *meter.Usage      `json:"usage,omitempty"`
	Output    any               `json:"output,omitempty"`
	Error     string            `json:"error,omitempty"`
	At        time.Time         `json:"at"`
}

// StreamOption customizes RunStream buffering, filtering, coalescing, and timeout.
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

// WithTextOnly drops verbose payload fields and non-text tool/diagnostic events to minimize allocations.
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
	ch           <-chan StreamEvent
	done         <-chan struct{}
	cancel       func()
	abandon      func()
	chunksCalled atomic.Bool
	report       RunReport
	err          error
}

// Chunks returns the stream of stage and workflow lifecycle events; it closes once all queued events drain.
func (s *Stream) Chunks() <-chan StreamEvent {
	s.chunksCalled.Store(true)
	return s.ch
}

// Wait blocks until the workflow finishes and returns its final RunReport and error without consuming Chunks().
func (s *Stream) Wait() (RunReport, error) {
	<-s.done
	if !s.chunksCalled.Load() && s.abandon != nil {
		s.abandon()
	}
	return s.report, s.err
}

// Cancel stops the underlying workflow run.
func (s *Stream) Cancel() { s.cancel() }

// AsReader returns an io.Reader yielding EventStageDelta text chunks sequentially until the stream closes.
func (s *Stream) AsReader() io.Reader { return &streamReader{ch: s.Chunks()} }

type streamReader struct {
	ch  <-chan StreamEvent
	buf []byte
}

func (r *streamReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		ev, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		if ev.Kind == EventStageDelta && ev.Delta != "" {
			r.buf = append(r.buf, ev.Delta...)
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// RunStream executes doc asynchronously, streaming stage events without ever blocking producers on Chunks().
func (e *Engine) RunStream(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor, opts ...StreamOption,
) *Stream {
	cfg := resolveStreamConfig(opts)
	runCtx, userCancel := streamContext(ctx, cfg.timeout)
	ch := make(chan StreamEvent, cfg.bufferSize)
	done := make(chan struct{})
	stop, closeStop, finished := deliveryStop(runCtx)
	sink := newStreamSink(ch, stop, cfg)
	cancel := func() { closeStop(); userCancel() }
	s := &Stream{ch: ch, done: done, cancel: cancel, abandon: sink.abandon}
	eng := e.withStreamSink(sink)
	go sink.runForwarder(ch)
	go func() {
		defer close(done)
		defer userCancel()
		rep, err := eng.Run(runCtx, doc, vars, exec)
		if runCtx.Err() != nil {
			closeStop()
		}
		finished.Store(true)
		s.report, s.err = rep, err
		doneEv := StreamEvent{
			Kind: EventWorkflowDone, Workflow: rep.Name, Status: rep.Status,
			ElapsedMS: rep.DurationMS, At: time.Now().UTC(),
		}
		if rep.Loop != nil {
			doneEv.Iteration = rep.Loop.Iterations
		}
		if err != nil {
			doneEv.Error = err.Error()
		}
		sink.finish(doneEv)
	}()
	return s
}

// deliveryStop closes stop on Cancel() or a run-time cancel/timeout; the post-run cleanup cancel never drops events.
func deliveryStop(runCtx context.Context) (<-chan struct{}, func(), *atomic.Bool) {
	stop := make(chan struct{})
	var once sync.Once
	closeStop := func() { once.Do(func() { close(stop) }) }
	finished := new(atomic.Bool)
	context.AfterFunc(runCtx, func() {
		if !finished.Load() {
			closeStop()
		}
	})
	return stop, closeStop, finished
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

// streamSink decouples producers from ch via coalesced deltas and an ordered backlog moved by one forwarder goroutine.
type streamSink struct {
	mu           sync.Mutex
	ch           chan<- StreamEvent
	ctxDone      <-chan struct{}
	abandoned    chan struct{}
	abandonOnce  sync.Once
	notify       chan struct{}
	cfg          streamConfig
	queue        []StreamEvent
	pending      map[string]*pendingDelta
	pendingOrder []string
	closed       bool
	inflight     bool // forwarder holds a popped event; direct delta sends would reorder it
}

func newStreamSink(ch chan<- StreamEvent, ctxDone <-chan struct{}, cfg streamConfig) *streamSink {
	return &streamSink{
		ch:        ch,
		ctxDone:   ctxDone,
		abandoned: make(chan struct{}),
		notify:    make(chan struct{}, 1),
		cfg:       cfg,
	}
}

func (s *streamSink) abandon() {
	s.abandonOnce.Do(func() { close(s.abandoned) })
}

func (s *streamSink) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func isTextOnlyDropped(kind EventKind) bool {
	switch kind {
	case EventToolCall, EventToolResult, EventStageThinking, EventStageUsage, EventStageStatus, EventStageError:
		return true
	}
	return false
}

// push never blocks on s.ch: deltas coalesce per (stage, path), and lifecycle/tool events enqueue in FIFO order.
func (s *streamSink) push(ev StreamEvent) {
	if s.cfg.textOnly {
		if isTextOnlyDropped(ev.Kind) {
			return
		}
		ev.Output = nil
		ev.Usage = nil
	}
	if ev.Kind == EventStageDelta {
		s.bufferDelta(ev)
		return
	}
	s.mu.Lock()
	s.flushPendingToQueueLocked()
	if !s.mergeQueuedLocked(ev) {
		s.queue = append(s.queue, ev)
	}
	s.mu.Unlock()
	s.signal()
}

// mergeQueuedLocked folds progress events into the queue tail so a stalled reader cannot grow the backlog unbounded.
func (s *streamSink) mergeQueuedLocked(ev StreamEvent) bool {
	if len(s.queue) == 0 {
		return false
	}
	last := &s.queue[len(s.queue)-1]
	if last.Kind != ev.Kind || deltaKey(*last) != deltaKey(ev) {
		return false
	}
	switch ev.Kind {
	case EventStageThinking:
		last.Delta += ev.Delta
	case EventStageUsage, EventStageStatus:
		*last = ev
	default:
		return false
	}
	return true
}

// finish flushes pending deltas, appends EventWorkflowDone, and marks the sink closed without blocking.
func (s *streamSink) finish(doneEv StreamEvent) {
	s.mu.Lock()
	s.flushPendingToQueueLocked()
	s.queue = append(s.queue, doneEv)
	s.closed = true
	s.mu.Unlock()
	s.signal()
}

func deltaKey(ev StreamEvent) string {
	if len(ev.Path) == 0 {
		return ev.Stage
	}
	return ev.Stage + "\x00" + strings.Join(ev.Path, "\x00")
}

func (s *streamSink) bufferDelta(ev StreamEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.flushInterval <= 0 && len(s.queue) == 0 && !s.inflight && len(s.pending) == 0 {
		select {
		case s.ch <- ev:
			return
		default:
		}
	}
	var now time.Time
	if s.cfg.flushInterval > 0 {
		now = time.Now()
	}
	if s.pending == nil {
		s.pending = make(map[string]*pendingDelta, 2)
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
	if len(s.queue) > 0 || s.inflight {
		return
	}
	s.tryFlushDeltaLocked(key)
}

func (s *streamSink) tryFlushDeltaLocked(key string) {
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
		// Channel full: retain coalesced text in p.buf so producers never stall.
	}
}

func (s *streamSink) flushPendingToQueueLocked() {
	if len(s.pendingOrder) == 0 {
		return
	}
	for _, key := range s.pendingOrder {
		if p := s.pending[key]; p != nil {
			ev := p.base
			ev.Delta = p.buf.String()
			s.queue = append(s.queue, ev)
		}
	}
	clear(s.pending)
	s.pendingOrder = s.pendingOrder[:0]
}

func (s *streamSink) popNext() (StreamEvent, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) > 0 {
		ev := s.queue[0]
		s.queue[0] = StreamEvent{}
		s.queue = s.queue[1:]
		if len(s.queue) == 0 {
			s.queue = s.queue[:0]
		}
		s.inflight = true
		return ev, true, s.closed
	}
	return StreamEvent{}, false, s.closed
}

// runForwarder drains queued events into ch in order, exiting promptly on abandon or post-cancel stall.
func (s *streamSink) runForwarder(ch chan StreamEvent) {
	defer close(ch)
	for {
		ev, ok, closed := s.popNext()
		if !ok {
			if closed {
				return
			}
			select {
			case <-s.notify:
			case <-s.abandoned:
				return
			}
			continue
		}
		ok = s.forwardEvent(ch, ev)
		s.mu.Lock()
		s.inflight = false
		s.mu.Unlock()
		if !ok {
			return
		}
	}
}

func (s *streamSink) forwardEvent(ch chan StreamEvent, ev StreamEvent) bool {
	// Always prefer delivering to a live reader first (even after Cancel() so draining readers get workflow_done).
	select {
	case ch <- ev:
		return true
	case <-s.abandoned:
		return false
	default:
	}
	select {
	case ch <- ev:
		return true
	case <-s.abandoned:
		return false
	case <-s.ctxDone:
		if ev.Kind == EventWorkflowDone {
			return s.deliverTerminalAfterCancel(ch, ev)
		}
		return true
	}
}

// deliverTerminalAfterCancel gives a draining reader after Cancel()/timeout a bounded window before closing ch.
func (s *streamSink) deliverTerminalAfterCancel(ch chan StreamEvent, ev StreamEvent) bool {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case ch <- ev:
		return true
	case <-s.abandoned:
		return false
	case <-timer.C:
		return false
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

// BridgeEvents returns an OnEvent callback and cleanup function that map workflow StreamEvents into telemetry spans.
// Attach onEvent to Engine.OnEvent, SubWorkflowOptions.OnEvent, or WithEventEmitter, and defer closeFn().
func BridgeEvents(ctx context.Context, tracer telemetry.Tracer) (onEvent func(StreamEvent), closeFn func()) {
	bridge := telemetry.NewSpanBridge(ctx, tracer)
	onEvent = func(ev StreamEvent) {
		var inTok, outTok int64
		if ev.Usage != nil {
			inTok = ev.Usage.InputTokens
			outTok = ev.Usage.OutputTokens
		}
		bridge.Handle(telemetry.StageEvent{
			Kind:         string(ev.Kind),
			Workflow:     ev.Workflow,
			Stage:        ev.Stage,
			AgentType:    ev.AgentType,
			Runner:       ev.Runner,
			Model:        ev.Model,
			Path:         ev.Path,
			Depth:        ev.Depth,
			Iteration:    ev.Iteration,
			Status:       string(ev.Status),
			ElapsedMS:    ev.ElapsedMS,
			ToolName:     ev.ToolName,
			InputTokens:  inTok,
			OutputTokens: outTok,
			Error:        ev.Error,
			At:           ev.At,
		})
	}
	return onEvent, bridge.Close
}
