package live

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Bounds on a client's one request line: the time it may take to arrive and its size in bytes.
const (
	requestWait  = 5 * time.Second
	requestBytes = 1 << 20
)

// Request uses the public stream schema so each connection is a single versioned turn request.
type Request struct {
	Schema    int    `json:"schema"`
	Prompt    string `json:"prompt"`
	Steer     bool   `json:"steer"`
	Interrupt bool   `json:"interrupt,omitempty"`
	Close     bool   `json:"close,omitempty"`
}

func (s *Session) accept() {
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.registry.record(err)
				s.registry.record(s.Close())
			}
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			s.registry.record(conn.Close())
			return
		}
		s.connections[conn] = true
		s.mu.Unlock()
		go s.serve(conn)
	}
}

// serve reads one bounded NDJSON request line from a same-uid peer and answers it.
func (s *Session) serve(conn *net.UnixConn) {
	defer s.release(conn)
	uid, err := proc.PeerUID(conn)
	if err != nil {
		s.registry.record(err)
		return
	}
	if uid != os.Getuid() {
		s.registry.record(fmt.Errorf("live: peer uid %d differs from process uid", uid))
		return
	}
	if err := conn.SetReadDeadline(time.Now().Add(requestWait)); err != nil {
		s.registry.record(fmt.Errorf("live request deadline: %w", err))
		return
	}
	line, err := bufio.NewReader(io.LimitReader(conn, requestBytes)).ReadBytes('\n')
	if err != nil {
		s.registry.record(fmt.Errorf("live request line: %w", err))
		return
	}
	var request Request
	if err := json.Unmarshal(line, &request); err != nil {
		s.registry.record(s.reply(conn, "error", "invalid request JSON"))
		return
	}
	if request.Schema != event.StreamSchema {
		s.registry.record(s.reply(conn, "error", "unsupported request schema"))
		return
	}
	if request.Close {
		s.registry.record(s.reply(conn, "closed", "session closed"))
		s.registry.record(s.Close())
		return
	}
	s.registry.record(s.dispatch(conn, request))
}

func (s *Session) release(conn *net.UnixConn) {
	s.mu.Lock()
	owned := s.connections[conn]
	delete(s.connections, conn)
	s.mu.Unlock()
	if owned {
		s.registry.record(conn.Close())
	}
}

// dispatch starts a turn through Steer (SessionHandle has no SendTurn) or routes the request to the active turn.
func (s *Session) dispatch(conn *net.UnixConn, request Request) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.reply(conn, "error", "session closed")
	}
	active := s.active != nil
	if request.Interrupt {
		s.mu.Unlock()
		return s.interruptTurn(conn, active)
	}
	if active {
		s.mu.Unlock()
		return s.duringTurn(conn, request)
	}
	t := &turn{notify: make(chan struct{})}
	s.active = t
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
	if err := s.handle.Steer(s.ctx, request.Prompt); err != nil {
		s.mu.Lock()
		s.finishLocked(t, errors.New("live prompt submission failed"))
		s.mu.Unlock()
		s.registry.record(fmt.Errorf("live prompt submission: %w", err))
	}
	return s.stream(conn, t)
}

func (s *Session) interruptTurn(conn *net.UnixConn, active bool) error {
	if !active {
		return s.reply(conn, "idle", "no active turn to interrupt")
	}
	if err := s.handle.Cancel(s.ctx, status.CancelCanceling); err != nil {
		return errors.Join(err, s.reply(conn, "error", "interrupt failed: "+err.Error()))
	}
	return s.reply(conn, "interrupted", "")
}

func (s *Session) duringTurn(conn *net.UnixConn, request Request) error {
	if !request.Steer {
		err := s.registry.options.OnBusy(s.trace.Dispatch, request.Prompt)
		if err != nil {
			return errors.Join(err, s.reply(conn, "busy", "message callback failed; retain and retry input"))
		}
		return s.reply(conn, "busy", "message returned to caller")
	}
	if err := s.handle.Steer(s.ctx, request.Prompt); err != nil {
		return errors.Join(err, s.reply(conn, "error", "steer failed; retain and retry input"))
	}
	return s.reply(conn, "steered", "")
}

func (s *Session) stream(conn *net.UnixConn, t *turn) error {
	encoder := json.NewEncoder(conn)
	for {
		s.mu.Lock()
		lines, done, notify := t.lines, t.done, t.notify
		t.lines = nil
		s.mu.Unlock()
		for _, line := range lines {
			if err := encoder.Encode(line); err != nil {
				return fmt.Errorf("live stream write: %w", err)
			}
		}
		if done {
			return nil
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-notify:
		}
	}
}

func (s *Session) reply(conn *net.UnixConn, kind, text string) error {
	encoder := json.NewEncoder(conn)
	line := event.StreamEnvelope{Schema: event.StreamSchema, Trace: s.trace,
		Kind: kind, Text: text, Timestamp: time.Now()}
	if err := encoder.Encode(line); err != nil {
		return err
	}
	line.StreamMsg = subagents.StreamMsg{Kind: subagents.StreamDone, Timestamp: time.Now()}
	return encoder.Encode(line)
}
