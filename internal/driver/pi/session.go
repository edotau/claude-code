package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// exitGrace is how long Pi gets to leave after abort and stdin EOF before the group is killed.
const exitGrace = 3 * time.Second

const stderrKeep = 2048

// session owns one Pi child; the reader goroutine is its only writer of comp.
type session struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	dir       string
	spec      subagents.LaunchSpec
	plans     []subagents.AbilityPlan
	scrub     *redact.Scrubber
	stderr    tail
	events    chan subagents.StreamMsg
	done      chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	mu        sync.Mutex // guards stdin writes and cause
	stdinDone bool
	cause     status.ErrorKind // why the run was ended from outside; empty when it ended on its own
	comp      subagents.Completion
}

// tail keeps the last stderrKeep bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrKeep {
		t.buf = t.buf[len(t.buf)-stderrKeep:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.TrimSpace(t.buf))
}

// launch starts cmd and the goroutines that feed the prompt, read events and watch ctx.
func launch(ctx context.Context, cmd *exec.Cmd, dir string, spec subagents.LaunchSpec, plans []subagents.AbilityPlan) (*session, error) {
	isolate(cmd)
	cmd.WaitDelay = exitGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pi: stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pi: stdout: %w", err)
	}
	s := &session{cmd: cmd, stdin: stdin, dir: dir, spec: spec, plans: plans, scrub: scrubber(spec.Env),
		events: make(chan subagents.StreamMsg, 256), done: make(chan struct{}), closed: make(chan struct{})}
	cmd.Stderr = &s.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pi: start %s: %w", cmd.Path, err)
	}
	go func() { _ = s.send(map[string]any{"id": "turn-1", "type": "prompt", "message": spec.Prompt}) }()
	go s.watch(ctx)
	go s.read(stdout)
	return s, nil
}

// scrubber masks every launch-env value that could echo into stderr.
func scrubber(env []string) *redact.Scrubber {
	var vals []string
	for _, kv := range env {
		if _, v, ok := bytes.Cut([]byte(kv), []byte("=")); ok && len(v) >= 8 {
			vals = append(vals, string(v))
		}
	}
	return redact.NewScrubber(vals...)
}

// send writes one JSONL command to Pi's stdin.
func (s *session) send(cmd map[string]any) error {
	line, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stdinDone {
		return errors.New("pi: stdin closed")
	}
	_, err = s.stdin.Write(append(line, '\n'))
	return err
}

func (s *session) closeStdin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stdinDone {
		s.stdinDone = true
		_ = s.stdin.Close()
	}
}

// markCause records the first outside reason the run was ended.
func (s *session) markCause(kind status.ErrorKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cause == "" {
		s.cause = kind
	}
}

// watch ends the run when ctx ends: abort, stdin EOF, then the group kill after the grace.
func (s *session) watch(ctx context.Context) {
	select {
	case <-s.done:
		return
	case <-ctx.Done():
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		s.markCause(status.ErrTimeout)
	} else {
		s.markCause(status.ErrCanceled)
	}
	s.shutdown()
}

func (s *session) shutdown() {
	abort := make(chan struct{})
	go func() { _ = s.send(map[string]any{"type": "abort"}); close(abort) }()
	select {
	case <-abort:
	case <-time.After(time.Second): // a Pi that stops reading must not hold off the kill
	}
	s.closeStdin()
	select {
	case <-s.done:
	case <-time.After(exitGrace):
		_ = signalGroup(s.cmd.Process, true)
	}
}

// emit delivers one message unless the handle was closed; a slow consumer never loses state, only stream copies.
func (s *session) emit(m subagents.StreamMsg) {
	select {
	case s.events <- m:
	case <-s.closed:
	}
}

// read folds Pi's stdout until settle or EOF, then ends the child and records the Completion.
func (s *session) read(stdout io.Reader) {
	st := newState()
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			for _, m := range st.handle(bytes.TrimSpace(line), time.Now()) {
				s.emit(m)
			}
		}
		if err != nil || st.settled {
			break
		}
	}
	s.closeStdin() // stdin EOF is Pi's request for an orderly exit
	s.reap()
	s.finish(st)
}

// reap waits for the child, killing the whole group when it outlives the grace.
func (s *session) reap() {
	exited := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(exitGrace):
		_ = signalGroup(s.cmd.Process, true)
		<-exited
	}
	_ = signalGroup(s.cmd.Process, true) // descendants may outlive the leader
}

func (s *session) finish(st *state) {
	stat, kind, msg := st.verdict()
	s.mu.Lock()
	cause := s.cause
	s.mu.Unlock()
	if stat != status.DispatchOK && cause != "" && !st.settled {
		stat, kind, msg = status.DispatchFailed, cause, "pi run ended by "+string(cause)
		if cause == status.ErrCanceled {
			stat = status.DispatchCanceled
		}
	}
	if stat == status.DispatchFailed && kind == status.ErrTransient && st.rejected == "" {
		if tl := s.scrub.String(s.stderr.String()); tl != "" {
			msg += ": " + tl
		}
	}
	comp := subagents.Completion{Trace: s.spec.Trace, Status: stat, ErrorKind: kind, Error: msg, Route: s.spec.Route,
		Budget: s.spec.Budget, Usage: st.usage, Abilities: s.plans, At: time.Now()}
	if stat == status.DispatchOK {
		comp.Answer = st.text.String()
	} else {
		comp.PartialOutput = st.partial()
		s.emit(subagents.StreamMsg{Timestamp: time.Now(), Kind: subagents.StreamError, Text: msg})
	}
	s.comp = comp
	close(s.done)
	close(s.events)
}

// Events streams normalized messages; it closes when the run ends.
func (s *session) Events() <-chan subagents.StreamMsg { return s.events }

// Steer sends a steering message to the running turn.
func (s *session) Steer(_ context.Context, msg string) error {
	return s.send(map[string]any{"type": "steer", "message": msg})
}

// Cancel advances the cancel machine: abort, then stdin EOF and SIGTERM, then SIGKILL on the group.
func (s *session) Cancel(_ context.Context, phase status.CancelPhase) error {
	s.markCause(status.ErrCanceled)
	switch phase {
	case status.CancelCanceling:
		return s.send(map[string]any{"type": "abort"})
	case status.CancelSignaled:
		s.closeStdin()
		return signalGroup(s.cmd.Process, false)
	case status.CancelCanceled:
		return signalGroup(s.cmd.Process, true)
	}
	return fmt.Errorf("pi: unknown cancel phase %q", phase)
}

// Wait returns the Completion once the run ends; a ctx expiry returns the error and leaves the run going.
func (s *session) Wait(ctx context.Context) (subagents.Completion, error) {
	select {
	case <-s.done:
		return s.comp, nil
	case <-ctx.Done():
		return subagents.Completion{Trace: s.spec.Trace, Status: status.DispatchRunning, Route: s.spec.Route}, ctx.Err()
	}
}

// Close stops a run still going, then removes the private agent directory.
func (s *session) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.closed)
		if s.cmd != nil {
			select {
			case <-s.done:
			default:
				s.markCause(status.ErrCanceled)
				s.shutdown()
			}
		}
		if s.dir != "" {
			err = os.RemoveAll(s.dir)
		}
	})
	return err
}
