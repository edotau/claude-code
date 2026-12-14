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
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// exitGrace is how long Pi gets to leave after abort and stdin EOF before the group is killed.
const exitGrace = 3 * time.Second

const stderrKeep = 2048

// extensionLoadError starts Pi's stderr line for an extension that failed to load; it fails every start the same way.
const extensionLoadError = `Error: Extension "`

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
	cmdCh     chan workerCmd
	quit      chan struct{}
	mux       *IPCMux
	scratch   string
	setupAck  chan struct{}
	ackOnce   sync.Once
	mu        sync.Mutex // guards stdinDone and cause; never held across a write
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
func launch(
	ctx context.Context, cmd *exec.Cmd, dir string, spec subagents.LaunchSpec, plans []subagents.AbilityPlan, ipc IPCHandlers,
) (*session, error) {
	proc.PrepareGroup(cmd)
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
		events: make(chan subagents.StreamMsg, 256), done: make(chan struct{}), closed: make(chan struct{}),
		cmdCh: make(chan workerCmd), quit: make(chan struct{})}
	setup, err := s.startIPC(cmd, ipc)
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &s.stderr
	if err := cmd.Start(); err != nil {
		s.closeIPC()
		return nil, fmt.Errorf("pi: start %s: %w", cmd.Path, err)
	}
	go s.writeLoop()
	go s.open(setup)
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

// startIPC serves the staged extension's socket and returns the /turn-setup prompt the run sends first.
func (s *session) startIPC(cmd *exec.Cmd, ipc IPCHandlers) (string, error) {
	if s.dir == "" {
		return "", nil
	}
	if _, staged := readIPCStage(s.dir); !staged {
		return "", nil
	}
	setup, err := coldSetupPrompt(s.spec)
	if err != nil {
		return "", err
	}
	if s.mux, s.scratch, err = startStagedMux(s.dir, ipc); err != nil {
		return "", err
	}
	cmd.Env = append(cmd.Env, s.mux.Env())
	if setup != "" {
		s.setupAck = make(chan struct{})
	}
	return setup, nil
}

func (s *session) closeIPC() {
	if s.mux != nil {
		_ = s.mux.Close()
	}
	if s.scratch != "" {
		_ = os.RemoveAll(s.scratch)
	}
}

// open sends /turn-setup and waits for its answer, so handback and pacing are in place before the prompt runs.
func (s *session) open(setup string) {
	if setup != "" {
		err := s.send(context.Background(), map[string]any{"id": setupID, "type": "prompt", "message": setup})
		if err == nil {
			select {
			case <-s.setupAck:
			case <-s.done:
			case <-time.After(workerControlWait):
			}
		}
	}
	_ = s.send(context.Background(), map[string]any{"id": "turn-1", "type": "prompt", "message": promptFor(s.spec)})
}

// setupID is the RPC id of a cold run's /turn-setup prompt.
const setupID = "su-0"

// ackSetup consumes the /turn-setup response line and releases open; false for every other line.
func (s *session) ackSetup(line []byte) bool {
	if s.setupAck == nil || !bytes.Contains(line, []byte(`"`+setupID+`"`)) {
		return false
	}
	var ev struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type != "response" || ev.ID != setupID {
		return false
	}
	s.ackOnce.Do(func() { close(s.setupAck) })
	return true
}

// send hands one JSONL command to writeLoop and waits for the write; it returns when ctx ends even if Pi stalls.
func (s *session) send(ctx context.Context, cmd map[string]any) error {
	line, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	if s.cmdCh == nil || s.stdinClosed() {
		return errStdinClosed
	}
	c := workerCmd{line: append(line, '\n'), done: make(chan error, 1)}
	select {
	case s.cmdCh <- c:
	case <-s.quit:
		return errStdinClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-c.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeLoop is the one stdin writer; closeStdin fails a blocked write and then ends the loop.
func (s *session) writeLoop() {
	for {
		select {
		case c := <-s.cmdCh:
			if s.stdinClosed() {
				c.done <- errStdinClosed
				continue
			}
			_, err := s.stdin.Write(c.line)
			c.done <- err
		case <-s.quit:
			return
		}
	}
}

var errStdinClosed = errors.New("pi: stdin closed")

func (s *session) stdinClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stdinDone
}

// closeStdin closes the pipe without the writer lock, which also fails a blocked write.
func (s *session) closeStdin() {
	s.mu.Lock()
	first := !s.stdinDone
	s.stdinDone = true
	s.mu.Unlock()
	if first && s.quit != nil {
		close(s.quit)
	}
	if first && s.stdin != nil {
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

// shutdown starts the kill timer first so no write or pipe close can hold off the group kill.
func (s *session) shutdown() {
	killed := make(chan struct{})
	timer := time.AfterFunc(exitGrace, func() { _ = proc.SignalGroup(s.cmd.Process, true); close(killed) })
	defer timer.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second) // a Pi that stops reading must not stall
	_ = s.send(ctx, map[string]any{"type": "abort"})
	cancel()
	s.closeStdin()
	_ = proc.SignalGroup(s.cmd.Process, false)
	select {
	case <-s.done:
	case <-killed:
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
	st.session = s.spec.SessionID // RPC mode prints no session line, so the id the run was started under is the record's
	coal := deltaCoalescer{emit: s.emit}
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 && !s.ackSetup(trimmed) {
			s.cancelExtensionDialog(trimmed)
			st.handleEach(trimmed, time.Now(), coal.push)
		}
		if err != nil || st.settled {
			break
		}
	}
	coal.flush()
	s.closeStdin() // stdin EOF is Pi's request for an orderly exit
	s.reap()
	s.closeIPC()
	s.finish(st)
}

func (s *session) cancelExtensionDialog(line []byte) {
	if !bytes.Contains(line, []byte(`"extension_ui_request"`)) {
		return
	}
	var req struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Method string `json:"method"`
	}
	if json.Unmarshal(line, &req) == nil && req.Type == "extension_ui_request" && isDialogUIMethod(req.Method) && req.ID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.send(ctx, map[string]any{"type": "extension_ui_response", "id": req.ID, "cancelled": true})
	}
}

// reap waits for the child, killing the whole group when it outlives the grace.
func (s *session) reap() {
	exited := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(exitGrace):
		_ = proc.SignalGroup(s.cmd.Process, true)
		<-exited
	}
	_ = proc.SignalGroup(s.cmd.Process, true) // descendants may outlive the leader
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
			if strings.Contains(tl, extensionLoadError) {
				kind = status.ErrFatal
			}
		}
	}
	comp := subagents.Completion{Trace: s.spec.Trace, Status: stat, ErrorKind: kind, Error: msg, Route: s.spec.Route,
		Budget: s.spec.Budget, Usage: st.usage, Abilities: s.plans, At: time.Now()}
	comp.Evidence.SetTerminal(st.settled)
	if stat == status.DispatchOK {
		comp.Answer = st.answer()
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
func (s *session) Steer(ctx context.Context, msg string) error {
	return s.send(ctx, map[string]any{"type": "steer", "message": msg})
}

// Cancel advances the cancel machine: abort, then stdin EOF and SIGTERM, then SIGKILL on the group.
func (s *session) Cancel(ctx context.Context, phase status.CancelPhase) error {
	s.markCause(status.ErrCanceled)
	switch phase {
	case status.CancelCanceling:
		return s.send(ctx, map[string]any{"type": "abort"})
	case status.CancelSignaled:
		s.closeStdin()
		return proc.SignalGroup(s.cmd.Process, false)
	case status.CancelCanceled:
		return proc.SignalGroup(s.cmd.Process, true)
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
