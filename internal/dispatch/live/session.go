package live

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Session retains exclusive ownership of Events and closes the underlying handle exactly once.
type Session struct {
	mu          sync.Mutex
	registry    *Registry
	trace       subagents.Trace
	path        string
	handle      subagents.SessionHandle
	listener    *net.UnixListener
	ctx         context.Context
	cancel      context.CancelFunc
	closed      bool
	closeDone   chan struct{}
	closeErr    error
	timer       *time.Timer
	idleUntil   time.Time
	active      *turn
	connections map[*net.UnixConn]bool
}

type turn struct {
	lines    []event.StreamEnvelope
	notify   chan struct{}
	done     bool
	text     strings.Builder
	thinking strings.Builder
	failure  string
	partial  string
}

func newSession(r *Registry, trace subagents.Trace, path string, handle subagents.SessionHandle) (*Session, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("live listen: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Session{registry: r, trace: trace, path: path, handle: handle, listener: listener,
		ctx: ctx, cancel: cancel, closeDone: make(chan struct{}), connections: make(map[*net.UnixConn]bool)}, nil
}

// Path lets callers connect without rebuilding the dispatch socket name.
func (s *Session) Path() string { return s.path }

// Done closes once the held session has shut down and released its socket and handle.
func (s *Session) Done() <-chan struct{} { return s.closeDone }

// Close interrupts socket I/O before releasing the handle, so unread clients cannot retain a session.
func (s *Session) Close() error { return s.close(false) }

func (s *Session) close(idleOnly bool) error {
	s.mu.Lock()
	if idleOnly && (s.active != nil || time.Now().Before(s.idleUntil)) {
		s.mu.Unlock()
		return nil
	}
	if s.closed {
		s.mu.Unlock()
		<-s.closeDone
		return s.closeErr
	}
	s.closed = true
	s.cancel()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	err := s.shutdown()
	s.registry.remove(s)
	s.mu.Lock()
	s.closeErr = err
	close(s.closeDone)
	s.mu.Unlock()
	return err
}

func (s *Session) shutdown() error {
	errs := []error{s.listener.Close()}
	s.mu.Lock()
	for conn := range s.connections {
		errs = append(errs, conn.Close())
		delete(s.connections, conn)
	}
	if s.active != nil {
		s.finishLocked(s.active, errors.New("live session closed"))
	}
	s.mu.Unlock()
	errs = append(errs, s.handle.Close())
	return errors.Join(errs...)
}

func (s *Session) armIdle() {
	if s.closed || s.active != nil {
		return
	}
	s.idleUntil = time.Now().Add(s.registry.options.IdleExpiry)
	s.timer = time.AfterFunc(s.registry.options.IdleExpiry, s.expire)
}

func (s *Session) expire() { s.registry.record(s.close(true)) }

func (s *Session) pump() {
	events := s.handle.Events()
	for {
		select {
		case <-s.ctx.Done():
			return
		case msg, ok := <-events:
			if !ok {
				s.ended()
				return
			}
			s.receive(msg)
		}
	}
}

func (s *Session) receive(msg subagents.StreamMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.active
	if t == nil {
		return
	}
	if msg.Kind == subagents.StreamDone {
		s.finishLocked(t, nil)
		return
	}
	if msg.Kind == subagents.StreamText {
		t.text.WriteString(msg.Text)
	}
	if msg.Kind == subagents.StreamThinking {
		t.thinking.WriteString(msg.Text)
	}
	if msg.Kind == subagents.StreamError {
		t.failure = strings.TrimSpace(strings.Join([]string{t.failure, msg.Text}, "\n"))
		if t.failure == "" {
			t.failure = "driver reported an error"
		}
	}
	s.appendLocked(t, event.StreamEnvelope{Schema: event.StreamSchema, Trace: s.trace, StreamMsg: msg})
}

func (s *Session) ended() {
	completion, err := s.handle.Wait(s.ctx)
	s.mu.Lock()
	if s.active != nil {
		if completion.Error != "" {
			err = errors.Join(err, errors.New(completion.Error))
		}
		if err == nil {
			err = errors.New("live event stream ended before turn done")
		}
		s.active.partial = completion.PartialOutput
		s.finishLocked(s.active, err)
	}
	s.mu.Unlock()
	s.registry.record(s.Close())
}

func (s *Session) appendLocked(t *turn, line event.StreamEnvelope) {
	t.lines = append(t.lines, line)
	close(t.notify)
	t.notify = make(chan struct{})
}

func (s *Session) finishLocked(t *turn, err error) {
	if t.done {
		return
	}
	result := &subagents.Envelope{Schema: 2, Trace: s.trace, Status: status.DispatchOK, Answer: t.text.String()}
	if err != nil {
		t.failure = strings.TrimSpace(strings.Join([]string{t.failure, err.Error()}, "\n"))
	}
	if t.failure != "" {
		result.Status, result.ErrorKind, result.Error = status.DispatchFailed, status.ErrTransient, t.failure
		result.PartialOutput = t.text.String() + t.thinking.String()
		if t.partial != "" {
			result.PartialOutput = t.partial
		}
	}
	line := event.StreamEnvelope{Schema: event.StreamSchema, Trace: s.trace, Result: result,
		Kind: subagents.StreamDone, Timestamp: time.Now()}
	s.appendLocked(t, line)
	t.done = true
	if s.active == t {
		s.active = nil
		s.armIdle()
	}
}
