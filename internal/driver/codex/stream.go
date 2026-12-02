package codex

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"
)

// TurnError is a failed codex turn with the harness retry kind, so callers branch on type, not text.
type TurnError struct {
	Kind          retry.Kind
	Retryable     bool // worth another attempt: rate limit, transient server fault, or codex's own will_retry
	ContextWindow bool // the prompt overflowed the model's context; a retry on the same model cannot help
	After         time.Duration
	Message       string
}

func (e *TurnError) Error() string { return e.Message }

// RetryAfter lets retry.Classify honor the hint codex put in the message.
func (e *TurnError) RetryAfter() time.Duration { return e.After }

func newTurnError(message string, willRetry bool) *TurnError {
	c := retry.Classify("codex", errors.New(message), false)
	window := retry.IsContextOverflow(0, message) // codex's events carry no status or code: the text alone
	retryable := !window && (willRetry || c.Kind == retry.KindRateLimit || c.Kind == retry.KindTransient)
	return &TurnError{Kind: c.Kind, Retryable: retryable, ContextWindow: window, After: c.RetryAfter, Message: message}
}

type fileChange struct {
	Path string `json:"path"`
}

type codexEvent struct {
	Type      string `json:"type"`
	ThreadID  string `json:"thread_id"`
	Message   string `json:"message"`
	WillRetry bool   `json:"will_retry"`
	Item      struct {
		ID               string       `json:"id"`
		Type             string       `json:"type"` // agent_message | command_execution | error | reasoning | ...
		Text             string       `json:"text"`
		Command          string       `json:"command"`
		Status           string       `json:"status"`
		AggregatedOutput string       `json:"aggregated_output"`
		ExitCode         *int         `json:"exit_code"`
		Message          string       `json:"message"`
		Changes          []fileChange `json:"changes"` // file_change: the files the item touched
	} `json:"item"`
	Usage struct {
		InputTokens       int `json:"input_tokens"`
		CachedInputTokens int `json:"cached_input_tokens"`
		OutputTokens      int `json:"output_tokens"`
	} `json:"usage"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

type codexStreamState struct {
	res          wire.Result
	ans          wire.Answer
	failure      *TurnError
	retryError   *TurnError
	log          wire.StreamLog
	sink         wire.Sink
	onMeaningful func()
	idle         *agent.IdleTimeout
	running      map[string]bool // tool items started and not yet completed
	marked       map[string]bool // non-shell tool items already marked as replay progress
	cut          bool            // codex ended a response on the output token limit
	turnDone     bool            // the last turn ended with turn.completed
	stopTail     func()          // stops and joins the rollout usage tailer
}

// parseCodexIdle emits text, tools and usage, keeping the last message as the answer; a nil idle is no watch.
func parseCodexIdle(idle *agent.IdleTimeout) func(*bufio.Reader, wire.Sink, func(), ...wire.StreamLog) (wire.Result, error) {
	return func(br *bufio.Reader, sink wire.Sink, onMeaningful func(), logs ...wire.StreamLog) (res wire.Result, _ error) {
		state := codexStreamState{log: wire.PickLog(logs), sink: sink, onMeaningful: onMeaningful, idle: idle, running: map[string]bool{}, marked: map[string]bool{}}
		return state.parse(br)
	}
}

func (s *codexStreamState) parse(br *bufio.Reader) (res wire.Result, _ error) {
	defer func() {
		if s.stopTail != nil {
			s.stopTail()
		}
	}()
	tr, err := wire.DecodeEvents(br, s.log, "decode codex json", true, nil, func(ev codexEvent, _ *wire.TransportTracker) (bool, error) {
		s.observe(ev)
		return false, s.apply(ev)
	})
	res = s.res
	res.Transport, res.Answer = tr, s.ans.Last()
	if err != nil {
		return res, err
	}
	if s.failure == nil {
		s.failure = s.retryError
	}
	if s.failure != nil {
		if !s.turnDone { // an answer from a turn that failed or was cut off is not the result
			res.Answer = ""
		}
		if s.cut { // an output-limit stop, even when a later generic turn.failed replaced its message
			return res, retry.WithBudget(s.failure, retry.BudgetOutput)
		}
		return res, s.failure
	}
	if !s.turnDone { // interim text without turn.completed is a cut-off run, not an answer
		res.Answer = ""
		return res, fmt.Errorf("codex: stream ended without turn.completed: %w", io.ErrUnexpectedEOF)
	}
	return res, nil
}

// observe re-arms the idle window per event: a retry notice is no progress, a running tool holds the window off.
func (s *codexStreamState) observe(ev codexEvent) {
	if s.idle == nil {
		return
	}
	if strings.HasPrefix(ev.Type, "turn.") {
		clear(s.running) // an item its turn never completed must not hold the window off for the rest of the run
	}
	if ev.WillRetry {
		return
	}
	if strings.HasPrefix(ev.Type, "item.") {
		s.idle.Spoke()
		if codexToolItem(ev.Item.Type) {
			switch ev.Type {
			case "item.started":
				s.running[ev.Item.ID] = true
			case "item.completed":
				delete(s.running, ev.Item.ID)
			}
		}
	}
	if len(s.running) > 0 { // a long tool call emits nothing until it ends
		s.idle.ToolCall()
		s.idle.Pause()
		return
	}
	s.idle.Beat(ev.Type)
}

func codexToolItem(typ string) bool {
	return typ == "command_execution" || typ == "file_change" || typ == "mcp_tool_call" || typ == "collab_tool_call" || typ == "web_search"
}

func (s *codexStreamState) apply(ev codexEvent) error {
	if strings.Contains(cmp.Or(ev.Message, ev.Error.Message), "Incomplete response returned, reason: max_output_tokens") {
		s.cut = true
	}
	if err := s.markTool(ev); err != nil {
		return err
	}
	switch ev.Type {
	case "thread.started":
		s.res.SessionID = ev.ThreadID
		s.startTail(ev.ThreadID)
	case "item.completed":
		return s.completedItem(ev)
	case "item.started":
		return s.startedItem(ev)
	case "turn.started":
		s.turnDone = false
	case "turn.completed":
		s.turnDone = true
		s.retryError = nil
		u := ev.Usage
		s.res.Usage.InputTokens += max(0, u.InputTokens-u.CachedInputTokens)
		s.res.Usage.CacheReadTokens += u.CachedInputTokens
		s.res.Usage.OutputTokens += u.OutputTokens
		s.log.Emit("result", fmt.Sprintf("turn finished, tokens in=%d out=%d", u.InputTokens, u.OutputTokens))
	case "turn.failed":
		s.failure = newTurnError(cmp.Or(ev.Message, ev.Error.Message, "codex turn failed"), ev.WillRetry)
		return wire.EmitError(s.log, s.sink, s.failure.Message)
	case "error":
		message := cmp.Or(ev.Message, ev.Error.Message, "codex turn failed")
		s.retryError = newTurnError(message, ev.WillRetry)
		if !ev.WillRetry {
			return wire.EmitError(s.log, s.sink, message)
		}
		s.log.Emit("warning", message)
		return s.sink.Emit(wire.Event{Type: wire.EventProgress, Text: message, Status: "warning"})
	}
	return nil
}

func (s *codexStreamState) startTail(threadID string) {
	if s.stopTail == nil && threadID != "" {
		locked := &lockedSink{Sink: s.sink} // the tailer emits from its own goroutine; RunSink is not safe for that
		s.sink = locked
		s.stopTail = tailRollout(threadID, locked)
	}
}

// markTool emits one bare progress mark per non-shell tool item, so a retry never replays its effects.
func (s *codexStreamState) markTool(ev codexEvent) error {
	it := ev.Item
	if ev.Type != "item.started" && ev.Type != "item.completed" || it.Type == "command_execution" ||
		!codexToolItem(it.Type) || s.marked[it.ID] {
		return nil
	}
	s.marked[it.ID] = true
	s.log.Emit("tool", it.Type)
	return s.sink.Emit(wire.Event{Type: wire.EventProgress, Text: it.Type})
}

func (s *codexStreamState) startedItem(ev codexEvent) error {
	if ev.Item.Type != "command_execution" {
		return nil
	}
	tool := wire.ToolEvent("shell", ev.Item.ID)
	tool.Text = ev.Item.Command
	if err := s.sink.Emit(tool); err != nil {
		return err
	}
	s.log.Emit("tool", ev.Item.Command)
	return nil
}

func (s *codexStreamState) completedItem(ev codexEvent) error {
	it := ev.Item
	switch it.Type {
	case "agent_message":
		if it.Text == "" {
			return nil
		}
		if s.onMeaningful != nil {
			s.onMeaningful()
		}
		if err := s.ans.Emit(s.sink, it.Text, true); err != nil {
			return err
		}
		s.log.Emit("assistant", it.Text)
	case "command_execution":
		status := it.Status
		if it.ExitCode != nil {
			status = fmt.Sprintf("%s (exit %d)", status, *it.ExitCode)
		}
		return s.sink.Emit(wire.Event{Type: wire.EventToolResult,
			Tool: &wire.ToolRef{Name: "shell", ID: it.ID}, Text: it.AggregatedOutput, Status: status})
	case "file_change":
		s.collectChanges(it.Status, it.Changes)
	case "error":
		message := cmp.Or(it.Message, it.Text, "codex item error")
		s.log.Emit("warning", message)
		return s.sink.Emit(wire.Event{Type: wire.EventProgress, Text: message, Status: "warning"})
	}
	return nil
}

func (s *codexStreamState) collectChanges(status string, changes []fileChange) {
	if status != "completed" {
		return
	}
	for _, c := range changes {
		s.res.Written = append(s.res.Written, c.Path)
	}
}

const rolloutPoll = 2 * time.Second

type lockedSink struct {
	mu sync.Mutex
	wire.Sink
}

func (l *lockedSink) Emit(ev wire.Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Sink.Emit(ev)
}

// tailRollout emits live usage from the thread's rollout file until the returned stop is called, which joins it.
func tailRollout(threadID string, sink wire.Sink) (stop func()) {
	done, exited := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(exited)
		var path string
		var off int64
		tick := time.NewTicker(rolloutPoll)
		defer tick.Stop()
		for {
			if path == "" {
				path = findRollout(threadID)
			}
			if path != "" {
				var u *wire.Usage
				if off, u = readTokenCounts(path, off); u != nil {
					_ = sink.Emit(wire.Event{Type: wire.EventUsage, Usage: u})
				}
			}
			select {
			case <-done:
				return
			case <-tick.C:
			}
		}
	}()
	return func() { close(done); <-exited }
}

// findRollout matches any date dir: codex names it by its own clock. Every error means no live tokens.
func findRollout(threadID string) string {
	matches, err := filepath.Glob(filepath.Join(codexHome(), "sessions", "*", "*", "*", "rollout-*-"+threadID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	return matches[0]
}

// readTokenCounts returns the offset past the last whole line and the newest cumulative total in the new lines.
func readTokenCounts(path string, off int64) (int64, *wire.Usage) {
	f, err := os.Open(path)
	if err != nil {
		return off, nil
	}
	defer f.Close()
	if _, err = f.Seek(off, io.SeekStart); err != nil {
		return off, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return off, nil
	}
	end := bytes.LastIndexByte(data, '\n') + 1
	var last *wire.Usage
	for line := range bytes.SplitSeq(data[:end], []byte{'\n'}) {
		if !bytes.Contains(line, []byte(`"token_count"`)) { // skip decoding the bulky item records
			continue
		}
		var rec struct {
			Payload struct {
				Type string `json:"type"`
				Info struct {
					Total struct {
						Input  int `json:"input_tokens"`
						Cached int `json:"cached_input_tokens"`
						Output int `json:"output_tokens"`
					} `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &rec) != nil || rec.Payload.Type != "token_count" {
			continue
		}
		t := rec.Payload.Info.Total // same mapping as turn.completed in stream.go
		last = &wire.Usage{InputTokens: max(0, t.Input-t.Cached), CacheReadTokens: t.Cached, OutputTokens: t.Output}
	}
	return off + int64(end), last
}
