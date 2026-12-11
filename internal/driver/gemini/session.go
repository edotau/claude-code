package gemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// killGrace is how long agy gets after SIGTERM before its group is killed; it also bounds pipe draining.
const killGrace = 2 * time.Second

// ErrNoFirstEvent prefixes a completion whose child exited or went silent before its first stream line.
var ErrNoFirstEvent = errors.New("gemini: no first event")

// Session is one running agy child; Ready closes on its first stdout line.
type Session struct {
	cmd    *exec.Cmd
	spec   subagents.LaunchSpec
	events chan subagents.StreamMsg
	ready  chan struct{}
	done   chan struct{}
	stop   chan struct{}

	mu           sync.Mutex
	parser       *Parser
	isReady      bool
	canceled     bool
	stalled      bool
	stallTimer   *time.Timer
	killTimer    *time.Timer
	eventsMu     sync.Mutex
	eventsClosed bool
	stopOnce     sync.Once
	comp         subagents.Completion
	startedAt    time.Time
}

func startSession(ctx context.Context, cmd *exec.Cmd, spec subagents.LaunchSpec) (*Session, error) {
	cmd.WaitDelay = killGrace
	proc.PrepareGroup(cmd)
	s := &Session{
		cmd: cmd, spec: spec, parser: NewParser(), startedAt: time.Now(),
		events: make(chan subagents.StreamMsg, 64),
		ready:  make(chan struct{}), done: make(chan struct{}), stop: make(chan struct{}),
	}
	stdout, stderr := &lineWriter{emit: s.onStdout}, &lineWriter{emit: s.onStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("gemini: start %s: %w", cmd.Path, err)
	}
	if spec.Budget.Stall > 0 {
		s.mu.Lock()
		s.stallTimer = time.AfterFunc(spec.Budget.Stall, s.onStall)
		s.mu.Unlock()
	}
	go s.watch(ctx)
	go s.supervise(stdout, stderr)
	return s, nil
}

// Events streams normalized messages; it closes after the last one, before Wait returns.
func (s *Session) Events() <-chan subagents.StreamMsg { return s.events }

// Ready closes when the first stdout line arrives: agy is up and talking.
func (s *Session) Ready() <-chan struct{} { return s.ready }

// Steer is unsupported: a one-shot agy turn reads stdin once and has no mid-turn input.
func (s *Session) Steer(context.Context, string) error {
	return fmt.Errorf("gemini: steer: %w", errors.ErrUnsupported)
}

// Cancel ends the whole process group; the canceled phase kills at once, earlier phases allow killGrace.
func (s *Session) Cancel(_ context.Context, phase status.CancelPhase) error {
	s.mu.Lock()
	s.canceled = true
	s.mu.Unlock()
	return s.terminate(phase == status.CancelCanceled)
}

// Wait returns the completion, or a running completion with the context error when ctx ends first.
func (s *Session) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-s.done:
		return s.comp, nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		return subagents.Completion{Trace: s.spec.Trace, Status: status.DispatchRunning,
			PartialOutput: s.parser.Streamed()}, ctx.Err()
	}
}

// Close cancels a running child, stops event delivery and waits for the child to be reaped.
func (s *Session) Close() error {
	var err error
	select {
	case <-s.done:
	default:
		err = s.Cancel(context.Background(), status.CancelCanceled)
	}
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
	return err
}

func (s *Session) watch(ctx context.Context) {
	select {
	case <-ctx.Done():
		if err := s.Cancel(context.Background(), status.CancelCanceling); err != nil {
			s.send(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamError, Text: "cancel: " + err.Error()})
		}
	case <-s.done:
	}
}

func (s *Session) onStall() {
	s.mu.Lock()
	hit := !s.isReady && !s.canceled
	s.stalled = s.stalled || hit
	s.mu.Unlock()
	if !hit {
		return
	}
	if err := s.terminate(false); err != nil {
		s.send(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamError, Text: "stall stop: " + err.Error()})
	}
}

// terminate signals the group, then kills it after killGrace unless the child is already reaped.
func (s *Session) terminate(force bool) error {
	select {
	case <-s.done:
		return nil
	default:
	}
	if force {
		return proc.SignalGroup(s.cmd.Process, true)
	}
	t := time.AfterFunc(killGrace, func() {
		select {
		case <-s.done:
		default:
			if err := proc.SignalGroup(s.cmd.Process, true); err != nil {
				s.send(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamError, Text: "kill: " + err.Error()})
			}
		}
	})
	s.mu.Lock()
	if s.killTimer != nil {
		s.killTimer.Stop()
	}
	s.killTimer = t
	s.mu.Unlock()
	return proc.SignalGroup(s.cmd.Process, false)
}

func (s *Session) onStdout(line []byte) {
	now := time.Now()
	s.mu.Lock()
	msgs := s.parser.Stdout(line, now)
	if !s.isReady {
		s.isReady = true
		close(s.ready)
	}
	s.mu.Unlock()
	s.send(msgs...)
}

func (s *Session) onStderr(line []byte) {
	s.mu.Lock()
	msgs := s.parser.Stderr(line, time.Now())
	s.mu.Unlock()
	s.send(msgs...)
}

// send blocks on a slow reader so no event is dropped; Close or supervise releases it safely without closing races.
func (s *Session) send(msgs ...subagents.StreamMsg) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventsClosed {
		return
	}
	for _, m := range msgs {
		select {
		case s.events <- m:
		case <-s.stop:
			return
		}
	}
}

func (s *Session) supervise(stdout, stderr *lineWriter) {
	waitErr := s.cmd.Wait()
	stdout.flush()
	stderr.flush()
	// The run is over: anything left in the group (agy's language server) is reaped with it.
	reapErr := proc.SignalGroup(s.cmd.Process, true)
	s.mu.Lock()
	if s.stallTimer != nil {
		s.stallTimer.Stop()
	}
	if s.killTimer != nil {
		s.killTimer.Stop()
	}
	c := s.outcome(waitErr, reapErr)
	sawResult := s.parser.sawResult
	s.mu.Unlock()
	if !sawResult {
		s.send(subagents.StreamMsg{Timestamp: c.At, Kind: subagents.StreamDone, Text: string(c.Status)})
	}
	s.comp = c
	s.eventsMu.Lock()
	s.eventsClosed = true
	close(s.events)
	s.eventsMu.Unlock()
	close(s.done)
}

// outcome overrides the stream's own result with what the session knows: cancel, stall, or no first event.
func (s *Session) outcome(waitErr, reapErr error) subagents.Completion {
	c := s.parser.Outcome(s.cmd.ProcessState.ExitCode())
	c.Trace, c.Route, c.Budget, c.Abilities, c.At = s.spec.Trace, s.spec.Route, s.spec.Budget, s.spec.Abilities, time.Now()
	partial := s.parser.Streamed()
	switch {
	case s.canceled:
		c.Status, c.ErrorKind, c.Answer, c.PartialOutput = status.DispatchCanceled, status.ErrCanceled, "", partial
		c.Error = "gemini: canceled"
		if !s.isReady {
			c.Error = ErrNoFirstEvent.Error() + ": canceled before the first event"
		}
	case s.stalled:
		c.Status, c.ErrorKind, c.Answer, c.PartialOutput = status.DispatchFailed, status.ErrTimeout, "", partial
		c.Error = fmt.Sprintf("%s within %s", ErrNoFirstEvent, s.spec.Budget.Stall)
		c.Limit = &meter.LimitHit{Budget: meter.BudgetStall, Limit: int64(s.spec.Budget.Stall.Seconds()),
			Observed: int64(c.At.Sub(s.startedAt).Seconds()), Unit: meter.BudgetStall.Unit(), At: c.At}
	case !s.isReady:
		c.Error = fmt.Sprintf("%s: agy exited %d before its first stream line: %s", ErrNoFirstEvent,
			s.cmd.ProcessState.ExitCode(), c.Error)
	}
	var exitErr *exec.ExitError
	// ErrWaitDelay only means a descendant held the pipe after agy exited; the stream is already complete.
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) {
		c.Error = joinText(c.Error, "wait: "+waitErr.Error())
		if c.Status == status.DispatchOK {
			c.Status, c.ErrorKind, c.PartialOutput, c.Answer = status.DispatchFailed, status.ErrTransient, partial, ""
		}
	}
	if reapErr != nil {
		c.Error = joinText(c.Error, "reap group: "+reapErr.Error())
	}
	return c
}

func joinText(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// lineWriter splits a child's output into lines for the parser; exec's copy goroutine is its only writer.
type lineWriter struct {
	buf  []byte
	emit func([]byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.emit(bytes.Clone(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
}

// flush delivers a final unterminated line, so a child killed mid-line still leaves its bytes.
func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = nil
	}
}
