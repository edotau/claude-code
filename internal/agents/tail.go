package agents

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

const agentsTailLine = "claude-code agents tail [--follow|-f] [--text-only] [--tools] [--last N] [--dir D] [--format text|json] <id>"

func runAgentsTail(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents tail", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", DispatchDir(), "dispatch record directory")
	format := fs.String("format", "text", "output format (text|json)")
	follow := fs.Bool("follow", false, "keep tailing until the dispatch ends")
	followShort := fs.Bool("f", false, "alias for --follow")
	textOnly := fs.Bool("text-only", false, "emit only streamed text chunks")
	toolsOnly := fs.Bool("tools", false, "emit only tool call and tool result chunks")
	last := fs.Int("last", 0, "show only the last N matching events initially (0 = all)")
	poll := fs.Duration("poll", 100*time.Millisecond, "poll interval when following")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsTailLine))
	if code != -1 {
		return code
	}
	if len(pos) != 1 {
		fmt.Fprintf(streams.Err, "claude-code agents tail: expected 1 dispatch id, got %d\n", len(pos))
		return verb.ExitUsage
	}
	if code := verb.CheckTextJSON(streams, "agents tail", nil, *format); code != -1 {
		return code
	}
	id := ids.DispatchID(strings.TrimSpace(pos[0]))
	if !id.IsValid() {
		return verb.FailRuntime(streams, "agents tail", fmt.Errorf("invalid dispatch id %q", pos[0]))
	}
	wantFollow := *follow || *followShort
	if wantFollow && *dir == DispatchDir() {
		if code, ok := tailViaDaemon(ctx, streams, id, *textOnly, *toolsOnly, *last, *format == "json"); ok {
			return code
		}
	}
	path := dispatchexec.New(*dir, nil, nil).EventsPath(id)
	if !wantFollow {
		if _, err := os.Stat(path); err != nil {
			if code, ok := renderRecordTailFallback(streams, *dir, id, *format == "json"); ok {
				return code
			}
			return verb.FailRuntime(streams, "agents tail", fmt.Errorf("open events for %s: %w", pos[0], err))
		}
	}
	stream := dispatchexec.TailEvents(ctx, path, dispatchexec.TailOptions{
		Follow:       wantFollow,
		PollInterval: *poll,
		TextOnly:     *textOnly,
		ToolsOnly:    *toolsOnly,
		Last:         *last,
	})
	return renderTailStream(streams, stream, *format == "json")
}

func tailViaDaemon(
	ctx context.Context, streams verb.IO, id ids.DispatchID, textOnly, toolsOnly bool, last int, asJSON bool,
) (int, bool) {
	if last > 0 { // --last buffers locally via TailEvents
		return 0, false
	}
	client := gateway.DaemonDispatchClient(ctx)
	if client == nil {
		return 0, false
	}
	var enc *json.Encoder
	if asJSON {
		enc = json.NewEncoder(streams.Out)
	}
	needNL, started := false, false
	err := client.Stream(ctx, id, func(line []byte) error {
		started = true
		var env event.StreamEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return nil
		}
		if !matchTailFilter(env, textOnly, toolsOnly) {
			return nil
		}
		if asJSON {
			return enc.Encode(env)
		}
		needNL = writeTailEvent(streams.Out, env, needNL)
		return nil
	})
	if err != nil && !started {
		return 0, false
	}
	if needNL {
		_, _ = io.WriteString(streams.Out, "\n")
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return verb.FailRuntime(streams, "agents tail", err), true
	}
	return verb.ExitOK, true
}

func matchTailFilter(env event.StreamEnvelope, textOnly, toolsOnly bool) bool {
	if !textOnly && !toolsOnly || env.Kind == subagents.StreamDone || env.Kind == subagents.StreamError {
		return true
	}
	if textOnly && env.Kind == subagents.StreamText {
		return true
	}
	return toolsOnly && (env.Kind == subagents.StreamToolUse || env.Kind == subagents.StreamToolResult)
}

func renderRecordTailFallback(streams verb.IO, dir string, id ids.DispatchID, asJSON bool) (int, bool) {
	row := lookupDispatches(tree.NewReader(dir).Read(), []string{string(id)})[0]
	if row.Dispatch == nil || !row.Dispatch.Status.Terminal() {
		return 0, false
	}
	d := row.Dispatch
	text := d.Answer
	if text == "" {
		text = d.PartialOutput
	}
	if asJSON {
		enc := json.NewEncoder(streams.Out)
		if text != "" {
			_ = enc.Encode(event.StreamEnvelope{Schema: event.StreamSchema, Trace: d.Trace,
				Timestamp: d.Time, Kind: subagents.StreamText, Text: text})
		}
		_ = enc.Encode(event.StreamEnvelope{
			Schema:    event.StreamSchema,
			Trace:     d.Trace,
			Timestamp: d.Time, Kind: subagents.StreamDone,
			Result: &subagents.Envelope{
				Evidence: d.Evidence,
				Schema:   event.StreamSchema, Trace: d.Trace, Status: d.Status,
				ErrorKind: d.ErrorKind, Error: d.Error, Route: d.Route, Answer: d.Answer, PartialOutput: d.PartialOutput,
				FirstTokenMS: d.FirstTokenMS, DurationMS: d.DurationMS,
			},
		})
		return verb.ExitOK, true
	}
	if text != "" {
		_, _ = io.WriteString(streams.Out, text)
		if !strings.HasSuffix(text, "\n") {
			_, _ = io.WriteString(streams.Out, "\n")
		}
	}
	fmt.Fprintf(streams.Out, "[done] %s\n", d.Status)
	return verb.ExitOK, true
}

func renderTailStream(streams verb.IO, stream *dispatchexec.EventStream, asJSON bool) int {
	var enc *json.Encoder
	if asJSON {
		enc = json.NewEncoder(streams.Out)
	}
	needNL := false
	for env := range stream.Chunks() {
		if asJSON {
			_ = enc.Encode(env)
			continue
		}
		needNL = writeTailEvent(streams.Out, env, needNL)
	}
	if needNL {
		_, _ = io.WriteString(streams.Out, "\n")
	}
	if err := stream.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return verb.FailRuntime(streams, "agents tail", err)
	}
	return verb.ExitOK
}

func writeTailEvent(w io.Writer, env event.StreamEnvelope, needNL bool) bool {
	switch env.Kind {
	case subagents.StreamText:
		if env.Text != "" {
			_, _ = io.WriteString(w, env.Text)
			return !strings.HasSuffix(env.Text, "\n")
		}
	case subagents.StreamThinking:
		return writeTaggedTail(w, "thinking", env.Text, needNL)
	case subagents.StreamToolUse:
		return writeTaggedTail(w, "tool", env.ToolName+" "+textx.Truncate(verb.OneLine(env.Text), 160), needNL)
	case subagents.StreamToolResult:
		return writeTaggedTail(w, "tool-result", env.ToolName, needNL)
	case subagents.StreamStatus:
		return writeTaggedTail(w, "status", env.Text, needNL)
	case subagents.StreamError:
		return writeTaggedTail(w, "error", env.Text, needNL)
	case subagents.StreamDone:
		statusText := "done"
		if env.Result != nil && env.Result.Status != "" {
			statusText = string(env.Result.Status)
		}
		return writeTaggedTail(w, "done", statusText, needNL)
	}
	return needNL
}

func writeTaggedTail(w io.Writer, tag, detail string, needNL bool) bool {
	if needNL {
		_, _ = io.WriteString(w, "\n")
	}
	if strings.TrimSpace(detail) == "" {
		fmt.Fprintf(w, "[%s]\n", tag)
		return false
	}
	fmt.Fprintf(w, "[%s] %s\n", tag, verb.OneLine(detail))
	return false
}

// streamedText joins the text messages of an events log; a missing log means nothing streamed.
func streamedText(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		var env event.StreamEnvelope
		if json.Unmarshal(sc.Bytes(), &env) == nil && env.Kind == subagents.StreamText {
			b.WriteString(env.Text)
		}
	}
	return b.String(), sc.Err()
}

// fanOutStreamHooks emits JSONL lifecycle events as leaves start, finish, or fail when --format stream is set.
func fanOutStreamHooks(format string, w io.Writer) workflow.Hooks {
	if format != "stream" {
		return workflow.Hooks{}
	}
	var mu sync.Mutex
	emit := func(ev map[string]any) {
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		mu.Lock()
		_, _ = w.Write(append(raw, '\n'))
		mu.Unlock()
	}
	return workflow.Hooks{
		Before: func(_ context.Context, id ids.DispatchID, b subagents.Brief) {
			emit(map[string]any{"kind": "leaf_start", "id": id, "goal": b.Goal, "agent": b.Route.Agent, "at": time.Now().UTC()})
		},
		After: func(_ context.Context, id ids.DispatchID, o subagents.LeafOutcome) {
			emit(map[string]any{"kind": "leaf_done", "id": id, "status": o.Status, "tokens": o.Usage.TotalTokens(), "at": time.Now().UTC()})
		},
		Error: func(_ context.Context, id ids.DispatchID, e subagents.DispatchError) {
			emit(map[string]any{"kind": "leaf_error", "id": id, "err_kind": e.Kind, "error": e.Message, "at": time.Now().UTC()})
		},
	}
}

func selectFanOutHooks(df dispatchFlags, streams verb.IO) workflow.Hooks {
	if df.rf.Format == dispatchStream {
		return fanOutStreamHooks(df.rf.Format, streams.Out)
	}
	if verb.StreamEnabled(df.stream) {
		return fanOutHumanStreamHooks(streams.Err)
	}
	return workflow.Hooks{}
}

func fanOutHumanStreamHooks(w io.Writer) workflow.Hooks {
	var mu sync.Mutex
	write := func(tag, detail string) {
		mu.Lock()
		writeTaggedTail(w, tag, detail, false)
		mu.Unlock()
	}
	return workflow.Hooks{
		Before: func(_ context.Context, id ids.DispatchID, b subagents.Brief) {
			write("started", fmt.Sprintf("%s %s %s", id, cmp.Or(strings.TrimSpace(b.AgentType), string(b.Route.Agent)), b.Goal))
		},
		After: func(_ context.Context, id ids.DispatchID, o subagents.LeafOutcome) {
			write("done", fmt.Sprintf("%s %s (%d tokens)", id, o.Status, o.Usage.TotalTokens()))
		},
		Error: func(_ context.Context, id ids.DispatchID, e subagents.DispatchError) {
			write("error", fmt.Sprintf("%s (%s) %s", id, e.Kind, e.Message))
		},
	}
}

// startHumanDispatchStream follows one dispatch's event log and renders tail-formatted progress to w.
func startHumanDispatchStream(
	ctx context.Context, w io.Writer, df *dispatchFlags, preview dispatchPreview,
) func(dispatchexec.Result) error {
	if df.dispatchID == "" && len(preview.Plan.Hops) > 0 {
		df.dispatchID = string(NewDispatchID(preview.Plan.Hops[0].Route.Agent, time.Now()))
	}
	id := ids.DispatchID(df.dispatchID)
	if len(preview.Plan.Hops) > 0 {
		r := preview.Plan.Hops[0].Route
		writeTaggedTail(w, "started", fmt.Sprintf("%s %s %s", id, cmp.Or(strings.TrimSpace(df.agentType), string(r.Agent)), r.DisplayModel()), false)
	}
	path := dispatchexec.New(DispatchDir(), nil, nil).EventsPath(id)
	followCtx, cancel := context.WithCancel(ctx)
	live := dispatchexec.TailEvents(followCtx, path, dispatchexec.TailOptions{Follow: true})
	printed, needNL, done := 0, false, make(chan struct{})
	go func() {
		defer close(done)
		for env := range live.Chunks() {
			needNL = writeTailEvent(w, env, needNL)
			printed++
		}
	}()
	return func(dispatchexec.Result) error {
		cancel()
		<-done
		seen := 0
		for env := range dispatchexec.TailEvents(ctx, path, dispatchexec.TailOptions{}).Chunks() {
			if seen++; seen > printed {
				needNL = writeTailEvent(w, env, needNL)
			}
		}
		if needNL {
			_, _ = io.WriteString(w, "\n")
		}
		return nil
	}
}

// startWaitStream follows one or more dispatch event logs to w; the returned stop func drains briefly and cancels.
func startWaitStream(ctx context.Context, w io.Writer, dir string, rawIDs []string) func() {
	followCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var mu sync.Mutex
	multi := len(rawIDs) > 1
	for _, raw := range rawIDs {
		id := ids.DispatchID(strings.TrimSpace(raw))
		if !id.IsValid() {
			continue
		}
		path := dispatchexec.New(dir, nil, nil).EventsPath(id)
		wg.Add(1)
		go func(id ids.DispatchID, path string) {
			defer wg.Done()
			followWaitDispatch(followCtx, w, &mu, id, path, multi)
		}(id, path)
	}
	return func() {
		time.Sleep(150 * time.Millisecond) // let tailers flush final settled events before canceling
		cancel()
		wg.Wait()
	}
}

func followWaitDispatch(ctx context.Context, w io.Writer, mu *sync.Mutex, id ids.DispatchID, path string, multi bool) {
	stream := dispatchexec.TailEvents(ctx, path, dispatchexec.TailOptions{Follow: true})
	if !multi {
		needNL := false
		for env := range stream.Chunks() {
			needNL = writeTailEvent(w, env, needNL)
		}
		if needNL {
			_, _ = io.WriteString(w, "\n")
		}
		return
	}
	var pending strings.Builder
	prefix := fmt.Sprintf("[%s] ", id)
	for env := range stream.Chunks() {
		writePrefixedTailEvent(w, mu, prefix, &pending, env)
	}
	flushPrefixedLine(w, mu, prefix, &pending)
}

func writePrefixedTailEvent(w io.Writer, mu *sync.Mutex, prefix string, pending *strings.Builder, env event.StreamEnvelope) {
	if env.Kind == subagents.StreamText {
		pending.WriteString(env.Text)
		if !strings.Contains(pending.String(), "\n") {
			return
		}
		lines := strings.Split(pending.String(), "\n")
		pending.Reset()
		pending.WriteString(lines[len(lines)-1])
		mu.Lock()
		for _, line := range lines[:len(lines)-1] {
			fmt.Fprintf(w, "%s%s\n", prefix, line)
		}
		mu.Unlock()
		return
	}
	flushPrefixedLine(w, mu, prefix, pending)
	var buf strings.Builder
	writeTailEvent(&buf, env, false)
	if buf.Len() == 0 {
		return
	}
	mu.Lock()
	for line := range strings.SplitSeq(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		fmt.Fprintf(w, "%s%s\n", prefix, line)
	}
	mu.Unlock()
}

func flushPrefixedLine(w io.Writer, mu *sync.Mutex, prefix string, pending *strings.Builder) {
	if pending.Len() == 0 {
		return
	}
	text := pending.String()
	pending.Reset()
	mu.Lock()
	fmt.Fprintf(w, "%s%s\n", prefix, text)
	mu.Unlock()
}

func writeDispatchTextResult(w io.Writer, preview dispatchPreview, res dispatchexec.Result) {
	c := res.Completion
	retried := ""
	if len(res.Tries) > len(preview.Plan.Hops) {
		retried = "  retried: same route after a cooldown"
	}
	fmt.Fprintf(w, "dispatch: %s  status: %s  hop: %d of %d%s%s\n", res.Record.ID, c.Status, res.Hop,
		max(len(preview.Plan.Hops), len(res.Tries)), retried, exposureNote(res.Record.Route))
	if c.Error != "" {
		verb.WriteLine(w, textx.WrapIndent(fmt.Sprintf("error (%s): %s", c.ErrorKind, c.Error), 80, 2))
	}
	verb.WriteLine(w, cmp.Or(c.Answer, c.PartialOutput))
}

func tailDispatchEvents(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var text strings.Builder
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var env event.StreamEnvelope
		if json.Unmarshal(sc.Bytes(), &env) != nil {
			continue
		}
		lines = appendStreamPreview(lines, &text, env)
	}
	if sc.Err() != nil {
		return nil
	}
	if s := strings.TrimSpace(text.String()); s != "" {
		lines = append(lines, strings.Split(s, "\n")...)
	}
	if len(lines) > followTailLines {
		lines = lines[len(lines)-followTailLines:]
	}
	return lines
}

func appendStreamPreview(lines []string, text *strings.Builder, env event.StreamEnvelope) []string {
	switch env.Kind {
	case subagents.StreamText:
		text.WriteString(env.Text)
	case subagents.StreamToolUse:
		if s := strings.TrimSpace(text.String()); s != "" {
			lines = append(lines, strings.Split(s, "\n")...)
			text.Reset()
		}
		lines = append(lines, "[tool] "+env.ToolName)
	case subagents.StreamStatus, subagents.StreamError:
		lines = append(lines, "["+env.Kind+"] "+strings.TrimSpace(env.Text))
	}
	return lines
}
