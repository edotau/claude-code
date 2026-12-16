package codex

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

type session struct {
	cmd          *exec.Cmd
	spec         subagents.LaunchSpec
	events       chan subagents.StreamMsg
	done         chan struct{}
	stopped      chan struct{}
	stopDelivery sync.Once
	mu           sync.Mutex
	finished     bool
	cause        error
	killErr      error
	sessionID    string
	result       subagents.Completion
	stream       streamState
}

func newSession(cmd *exec.Cmd, spec subagents.LaunchSpec) *session {
	return &session{cmd: cmd, spec: spec, events: make(chan subagents.StreamMsg, 64),
		done: make(chan struct{}), stopped: make(chan struct{}), sessionID: spec.SessionID,
		stream: streamState{seen: make(map[string]string)}}
}

func (h *session) Events() <-chan subagents.StreamMsg { return h.events }

func (h *session) Steer(ctx context.Context, msg string) error {
	return errors.New("codex exec cannot steer an in-flight turn; resume the session for another turn")
}

func (h *session) Cancel(ctx context.Context, phase status.CancelPhase) error {
	return h.stop(context.Canceled)
}

func (h *session) stop(cause error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopDelivery.Do(func() { close(h.stopped) })
	if h.finished || h.cause != nil {
		return h.killErr
	}
	h.cause = cause
	h.killErr = proc.SignalGroup(h.cmd.Process, true)
	return h.killErr
}

// watch stops the child on ctx cancellation so its signal error reaches Wait and Close.
func (h *session) watch(ctx context.Context) {
	select {
	case <-ctx.Done():
		if err := h.stop(ctx.Err()); err != nil {
			return
		}
	case <-h.done:
	}
}

func (h *session) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-h.done:
		return h.result, nil
	default:
	}
	select {
	case <-h.done:
		return h.result, nil
	case <-ctx.Done():
		return subagents.Completion{}, ctx.Err()
	}
}

func (h *session) Close() error {
	err := h.stop(context.Canceled)
	<-h.done
	return err
}

// emit sends msg, giving up once stopped so cancellation reaps the child without an Events reader.
func (h *session) emit(msg subagents.StreamMsg) {
	msg.Timestamp = time.Now().UTC()
	h.mu.Lock()
	if msg.SessionID != "" {
		h.sessionID = msg.SessionID
	}
	msg.SessionID = h.sessionID
	h.mu.Unlock()
	select {
	case h.events <- msg:
		return
	default:
	}
	select {
	case h.events <- msg:
	case <-h.stopped:
	}
}

func (h *session) run() {
	err := h.cmd.Wait()
	if errors.Is(err, exec.ErrWaitDelay) {
		if stopErr := h.stop(err); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
	}
	writer := h.cmd.Stdout.(*lineWriter)
	if len(writer.pending) != 0 {
		writer.line(writer.pending)
	}
	h.mu.Lock()
	h.finished = true
	h.result = h.completion(err)
	h.mu.Unlock()
	if h.result.Status != status.DispatchOK {
		h.emit(subagents.StreamMsg{Kind: subagents.StreamError, Text: h.result.Error})
	}
	h.emit(subagents.StreamMsg{Kind: subagents.StreamDone, Text: string(h.result.Status), Raw: h.stream.terminal})
	close(h.events)
	close(h.done)
}

func (h *session) completion(waitErr error) subagents.Completion {
	c := subagents.Completion{Trace: h.spec.Trace, Route: h.spec.Route, Budget: h.spec.Budget,
		Abilities: h.spec.Abilities, Usage: h.stream.usage, Answer: h.stream.answer.String(),
		Status: status.DispatchOK, SessionID: h.sessionID, At: time.Now().UTC()}
	if len(h.spec.OutputSchema) > 0 {
		c.Answer = textx.RelaxAnswer(h.spec.OutputSchema, h.stream.last)
	}
	c.Evidence.SetTerminal(h.stream.completed || h.stream.failed)
	switch {
	case errors.Is(h.cause, context.DeadlineExceeded):
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrTimeout, h.cause.Error()
		c.Limit = &meter.LimitHit{Budget: meter.BudgetDeadline, Unit: "seconds", Reason: c.Error, At: c.At}
	case errors.Is(h.cause, context.Canceled):
		c.Status, c.ErrorKind, c.Error = status.DispatchCanceled, status.ErrCanceled, h.cause.Error()
	case h.stream.parseErr != nil:
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrSchema, h.stream.parseErr.Error()
	case waitErr != nil:
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrFatal, fmt.Sprintf("codex: %v", waitErr)
	case !h.stream.completed || h.stream.failed:
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrTransient, "codex ended without a completed turn"
	}
	if c.Status != status.DispatchOK {
		c.PartialOutput = h.stream.partial.String()
		if h.stream.lastError != "" {
			c.Error += ": " + h.stream.lastError
		}
	}
	if h.killErr != nil {
		c.Error += ": signal process group: " + h.killErr.Error()
	}
	return c
}

type streamState struct {
	answer    strings.Builder
	last      string
	partial   strings.Builder
	usage     meter.Usage
	seen      map[string]string
	completed bool
	failed    bool
	terminal  []byte
	lastError string
	parseErr  error
}
