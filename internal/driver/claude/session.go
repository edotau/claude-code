package claude

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	eventBuffer = 1024
	killGrace   = 2 * time.Second
	maxLine     = 16 << 20
)

// Session is one running headless claude process; it implements subagents.SessionHandle.
type Session struct {
	spec     subagents.LaunchSpec
	cmd      *exec.Cmd
	ctrl     *controller // non-nil in spec.Live stream-json input mode
	stderr   *tailBuffer
	events   chan subagents.StreamMsg
	done     chan struct{}
	stopping chan struct{}
	stopOnce sync.Once
	stopWG   sync.WaitGroup

	mu       sync.Mutex
	text     strings.Builder
	thinking strings.Builder
	sid      string
	sawDone  bool
	final    line
	parseErr error
	stopWhy  error // set when we ended the process: context.Canceled or context.DeadlineExceeded
	comp     subagents.Completion
}

var _ subagents.SessionHandle = (*Session)(nil)

func newSession(ctx context.Context, spec subagents.LaunchSpec, cmd *exec.Cmd, out io.Reader, errBuf *tailBuffer, ctrl *controller) *Session {
	s := &Session{
		spec: spec, cmd: cmd, ctrl: ctrl, stderr: errBuf,
		events: make(chan subagents.StreamMsg, eventBuffer), done: make(chan struct{}), stopping: make(chan struct{}),
	}
	go s.watch(ctx)
	go s.run(out)
	return s
}

func (s *Session) signalStopping() {
	s.stopOnce.Do(func() {
		if s.stopping != nil {
			close(s.stopping)
		}
	})
}

// watch ends the process group when the start context ends before the process does.
func (s *Session) watch(ctx context.Context) {
	select {
	case <-ctx.Done():
		s.stop(ctx.Err())
	case <-s.done:
	}
}

// stop records why we ended the run, then terminates the group and kills it after a grace period.
func (s *Session) stop(why error) {
	s.signalStopping()
	s.mu.Lock()
	if s.stopWhy == nil {
		s.stopWhy = why
	}
	s.mu.Unlock()
	_ = proc.SignalGroup(s.cmd.Process, false)
	select {
	case <-s.done:
	case <-time.After(killGrace):
	}
	_ = proc.SignalGroup(s.cmd.Process, true) // reaches descendants that outlive the leader
}

// run reads stdout to EOF, waits for the process and publishes the completion.
func (s *Session) run(out io.Reader) {
	defer s.signalStopping()
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	for sc.Scan() {
		s.handle(sc.Bytes())
	}
	scanErr := sc.Err()
	if scanErr != nil {
		_, _ = io.Copy(io.Discard, out) // keep the child from blocking on a full pipe
	}
	waitErr := s.cmd.Wait()
	_ = proc.SignalGroup(s.cmd.Process, true) // descendants may still hold the group after the leader exits
	if s.ctrl != nil {
		_ = s.ctrl.Close(waitErr)
	}
	s.mu.Lock()
	s.comp = s.complete(waitErr, scanErr)
	s.mu.Unlock()
	close(s.done)
	close(s.events)
}

func (s *Session) handle(raw []byte) {
	msgs, l, err := normalize(raw, time.Now())
	s.mu.Lock()
	if err != nil {
		s.parseErr = fmt.Errorf("parse stream line: %w", err)
	}
	for _, m := range msgs {
		switch m.Kind {
		case subagents.StreamText:
			s.text.WriteString(m.Text)
		case subagents.StreamThinking:
			s.thinking.WriteString(m.Text)
		}
	}
	if l.SessionID != "" {
		s.sid = l.SessionID
	}
	if l.Type == "result" {
		s.sawDone, s.final = true, l
	}
	s.mu.Unlock()
	if s.ctrl != nil {
		s.ctrl.NotifyEvent(l.Type, l.Subtype)
	}
	for _, m := range msgs {
		select {
		case <-s.stopping:
			return
		default:
		}
		select {
		case s.events <- m:
		case <-s.stopping:
			return
		default: // a consumer that does not drain loses events, never blocks the process
		}
	}
}

// complete builds the terminal record; the caller holds mu.
func (s *Session) complete(waitErr, scanErr error) subagents.Completion {
	c := subagents.Completion{
		Trace: s.spec.Trace, Route: s.spec.Route, Budget: s.spec.Budget, Abilities: s.spec.Abilities,
		At: time.Now().UTC(),
	}
	c.Evidence.SetTerminal(s.sawDone)
	if s.sawDone && s.final.Usage != nil {
		c.Usage = s.final.Usage.meter()
	}
	isErr := s.final.IsError || strings.HasPrefix(s.final.Subtype, "error")
	cleanWait := waitErr == nil || errors.Is(waitErr, exec.ErrWaitDelay)
	switch {
	case s.stopWhy != nil:
		c.Status, c.ErrorKind, c.Error = status.DispatchCanceled, status.ErrCanceled, "canceled"
		if errors.Is(s.stopWhy, context.DeadlineExceeded) {
			c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrTimeout, "deadline exceeded"
		}
	case s.sawDone && !isErr && cleanWait:
		c.Status, c.Answer = status.DispatchOK, s.final.Result
		return c
	case s.sawDone && isErr:
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, kindFor(s.final.APIStatus), cmp.Or(s.final.Result, s.final.Subtype)
	default:
		c.Status, c.ErrorKind, c.Error = status.DispatchFailed, status.ErrFatal, s.exitReason(waitErr, scanErr)
	}
	c.PartialOutput = s.partial()
	return c
}

func (s *Session) exitReason(waitErr, scanErr error) string {
	reason := "claude ended without a result"
	switch {
	case scanErr != nil:
		reason = "read stream: " + scanErr.Error()
	case s.parseErr != nil:
		reason = s.parseErr.Error()
	case waitErr != nil:
		reason = waitErr.Error()
	}
	if tail := s.stderr.String(); tail != "" {
		reason += ": " + tail
	}
	return reason
}

// partial is the reasoning then the text streamed so far.
func (s *Session) partial() string {
	if s.thinking.Len() == 0 {
		return s.text.String()
	}
	return s.thinking.String() + "\n\n" + s.text.String()
}

// kindFor maps the vendor's HTTP status to an error kind.
func kindFor(code int) status.ErrorKind {
	switch {
	case code == 401 || code == 403:
		return status.ErrAuth
	case code == 429:
		return status.ErrRateLimit
	case code >= 500:
		return status.ErrTransient
	}
	return status.ErrFatal
}

// Events is the normalized stream; it closes when the process has ended.
func (s *Session) Events() <-chan subagents.StreamMsg { return s.events }

// SessionID is the vendor session id seen on the stream, empty before the first event.
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sid
}

// Steer sends or queues a follow-up user message when running in live stream-json mode.
func (s *Session) Steer(ctx context.Context, prompt string) error {
	if s.ctrl == nil {
		return errors.New("steer not supported in one-shot mode")
	}
	return s.ctrl.SendMessage(ctx, prompt)
}

// Cancel interrupts gracefully on CancelCanceling when steerable, falling back to process-group termination.
func (s *Session) Cancel(ctx context.Context, phase status.CancelPhase) error {
	if s.ctrl != nil && phase == status.CancelCanceling {
		if err := s.ctrl.Interrupt(ctx); err == nil {
			return nil
		}
	}
	if s.ctrl != nil {
		_ = s.ctrl.Close(context.Canceled)
	}
	if phase == status.CancelCanceled {
		s.signalStopping()
		_ = proc.SignalGroup(s.cmd.Process, true)
		return nil
	}
	s.stopWG.Add(1)
	go func() {
		defer s.stopWG.Done()
		s.stop(context.Canceled)
	}()
	return nil
}

// Wait blocks until the process has ended; a ctx end returns a timeout snapshot and leaves the run going.
func (s *Session) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-s.done:
		return s.comp, nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		return subagents.Completion{
			Trace: s.spec.Trace, Route: s.spec.Route, Status: status.DispatchFailed, ErrorKind: status.ErrTimeout,
			Error: "wait ended before the run did", PartialOutput: s.partial(), Usage: meter.Usage{}, At: time.Now().UTC(),
		}, ctx.Err()
	}
}

// Turn returns the last finished turn of a live session, whose process keeps waiting for the next message.
func (s *Session) Turn() (subagents.Completion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctrl == nil || !s.sawDone {
		return subagents.Completion{}, false
	}
	return s.complete(nil, nil), true
}

// Close ends a run that is still going and waits for its completion.
func (s *Session) Close() error {
	if s.ctrl != nil {
		_ = s.ctrl.Close(nil)
	}
	select {
	case <-s.done:
	default:
		s.stop(context.Canceled)
		<-s.done
	}
	s.stopWG.Wait()
	return nil
}
