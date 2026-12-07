package agents

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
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
	path := dispatchexec.New(*dir, nil, nil).EventsPath(id)
	if !*follow && !*followShort {
		if _, err := os.Stat(path); err != nil {
			return verb.FailRuntime(streams, "agents tail", fmt.Errorf("open events for %s: %w", pos[0], err))
		}
	}
	stream := dispatchexec.TailEvents(ctx, path, dispatchexec.TailOptions{
		Follow:       *follow || *followShort,
		PollInterval: *poll,
		TextOnly:     *textOnly,
		ToolsOnly:    *toolsOnly,
		Last:         *last,
	})
	return renderTailStream(streams, stream, *format == "json")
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
