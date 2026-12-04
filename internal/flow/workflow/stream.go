package workflow

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// EventKind identifies one lifecycle event emitted by Engine.RunStream.
type EventKind string

const (
	EventStageStart    EventKind = "stage_start"
	EventStageComplete EventKind = "stage_complete"
	EventWorkflowDone  EventKind = "workflow_done"
)

// StreamEvent is one workflow progress observation emitted while stages execute.
type StreamEvent struct {
	Kind      EventKind         `json:"kind"`
	Workflow  string            `json:"workflow"`
	Stage     string            `json:"stage,omitempty"`
	Status    status.WorkStatus `json:"status,omitempty"`
	ElapsedMS float64           `json:"elapsed_ms,omitempty"`
	Output    any               `json:"output,omitempty"`
	Error     string            `json:"error,omitempty"`
	At        time.Time         `json:"at"`
}

// Stream delivers live workflow progress events and the terminal RunReport.
type Stream struct {
	ch     <-chan StreamEvent
	done   <-chan struct{}
	cancel context.CancelFunc
	report RunReport
	err    error
}

// Chunks returns the stream of stage and workflow lifecycle events; it closes once execution finishes.
func (s *Stream) Chunks() <-chan StreamEvent { return s.ch }

// Wait blocks until the workflow finishes and returns its final RunReport and error.
func (s *Stream) Wait() (RunReport, error) {
	<-s.done
	return s.report, s.err
}

// Cancel stops the underlying workflow run.
func (s *Stream) Cancel() { s.cancel() }

// RunStream executes doc asynchronously, streaming stage start/complete events until completion.
func (e *Engine) RunStream(ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor) *Stream {
	runCtx, cancel := context.WithCancel(ctx)
	ch := make(chan StreamEvent, 64)
	done := make(chan struct{})
	s := &Stream{ch: ch, done: done, cancel: cancel}
	eng := *e
	prev := eng.OnEvent
	eng.OnEvent = func(ev StreamEvent) {
		if prev != nil {
			prev(ev)
		}
		select {
		case ch <- ev:
		case <-runCtx.Done():
		}
	}
	go func() {
		defer close(done)
		defer close(ch)
		defer cancel()
		rep, err := eng.Run(runCtx, doc, vars, exec)
		s.report, s.err = rep, err
		doneEv := StreamEvent{Kind: EventWorkflowDone, Workflow: rep.Name, Status: rep.Status, At: time.Now().UTC()}
		if err != nil {
			doneEv.Error = err.Error()
		}
		select {
		case ch <- doneEv:
		default:
		}
	}()
	return s
}

func (r *execution) emit(ev StreamEvent) {
	if r.engine.OnEvent == nil {
		return
	}
	ev.Workflow = r.doc.Name
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	}
	r.engine.OnEvent(ev)
}
