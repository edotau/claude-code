package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
)

type wireEvent struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id"`
	Message  string          `json:"message"`
	Error    json.RawMessage `json:"error"`
	Item     json.RawMessage `json:"item"`
	Usage    *wireUsage      `json:"usage"`
}

type wireUsage struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Reasoning  int64 `json:"reasoning_output_tokens"`
}

type wireItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Text    string `json:"text"`
	Command string `json:"command"`
	Output  string `json:"aggregated_output"`
	Tool    string `json:"tool"`
}

// exec's writer copies stdout independently, so cancellation can still reap a blocked or silent CLI.
type lineWriter struct {
	session *session
	pending []byte
}

func (w *lineWriter) Write(data []byte) (int, error) {
	w.pending = append(w.pending, data...)
	for {
		pos := bytes.IndexByte(w.pending, '\n')
		if pos < 0 {
			break
		}
		w.line(w.pending[:pos])
		w.pending = w.pending[pos+1:]
	}
	return len(data), nil
}

func (w *lineWriter) line(line []byte) {
	if len(bytes.TrimSpace(line)) == 0 {
		return
	}
	raw := bytes.Clone(line)
	if err := w.session.consume(raw); err != nil {
		w.session.stream.parseErr = errors.Join(w.session.stream.parseErr, err)
		w.session.emit(subagents.StreamMsg{Kind: subagents.StreamError, Text: err.Error(), Raw: raw})
		if stopErr := w.session.stop(err); stopErr != nil {
			return
		}
	}
}

func (h *session) consume(raw []byte) error {
	var event wireEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return fmt.Errorf("decode codex event: %w", err)
	}
	msg := subagents.StreamMsg{Kind: subagents.StreamStatus, Raw: raw, SessionID: event.ThreadID}
	switch event.Type {
	case "item.started", "item.updated", "item.completed":
		return h.item(event, raw)
	case "turn.completed":
		h.stream.completed, h.stream.terminal = true, raw
		if event.Usage != nil {
			u := event.Usage
			usage := meter.Usage{InputTokens: max(0, u.Input-u.Cached-u.CacheWrite), OutputTokens: u.Output,
				CacheReadTokens: u.Cached, CacheWriteTokens: u.CacheWrite, ReasoningTokens: u.Reasoning, Requests: 1}
			h.stream.usage = h.stream.usage.Add(usage)
			msg.Kind, msg.Usage = subagents.StreamUsage, &usage
		}
	case "turn.failed", "error":
		msg.Kind, msg.Text = subagents.StreamError, event.Message
		if len(event.Error) != 0 {
			msg.Text = errorText(event.Error)
		}
		if msg.Text == "" {
			msg.Text = "codex reported " + event.Type
		}
		h.stream.lastError = msg.Text
		if event.Type == "turn.failed" {
			h.stream.failed, h.stream.terminal = true, raw
		}
	default:
		msg.Text = event.Type
	}
	h.emit(msg)
	return nil
}

func errorText(raw json.RawMessage) string {
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	return string(raw)
}

func (h *session) item(event wireEvent, raw []byte) error {
	var item wireItem
	if err := json.Unmarshal(event.Item, &item); err != nil {
		return fmt.Errorf("decode codex item: %w", err)
	}
	msg := subagents.StreamMsg{Kind: subagents.StreamStatus, Raw: raw}
	switch item.Type {
	case "agent_message", "reasoning":
		msg.Kind = subagents.StreamText
		if item.Type == "reasoning" {
			msg.Kind = subagents.StreamThinking
		}
		key := item.Type + ":" + item.ID
		msg.Text = strings.TrimPrefix(item.Text, h.stream.seen[key])
		h.stream.seen[key] = item.Text
		if msg.Kind == subagents.StreamText {
			h.stream.answer.WriteString(msg.Text)
			h.stream.last = item.Text
		}
		h.stream.partial.WriteString(msg.Text)
	case "command_execution", "mcp_tool_call", "file_change", "web_search", "collab_tool_call":
		msg.Kind, msg.ToolName = subagents.StreamToolUse, item.Type
		if item.Tool != "" {
			msg.ToolName = item.Tool
		}
		msg.Text = item.Command
		if event.Type == "item.completed" {
			msg.Kind, msg.Text = subagents.StreamToolResult, item.Output
		}
		if msg.Text == "" {
			msg.Text = string(event.Item)
		}
	case "error":
		msg.Kind, msg.Text = subagents.StreamError, item.Text
		h.stream.lastError = item.Text
	default:
		msg.Text = item.Type
	}
	h.emit(msg)
	return nil
}
