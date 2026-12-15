package claude

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// line is the union of the stream-json fields this driver reads.
type line struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	// Structured is the report the CLI validated against --json-schema; it is the answer when present.
	Structured json.RawMessage `json:"structured_output"`
	IsError    bool            `json:"is_error"`
	APIStatus  int             `json:"api_error_status"`
	Usage      *usage          `json:"usage"`
	TotalCost  float64         `json:"total_cost_usd"`
	Event      struct {
		Type  string `json:"type"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	} `json:"event"`
	Message struct {
		Content []block `json:"content"`
	} `json:"message"`
}

type block struct {
	Type    string          `json:"type"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
}

type usage struct {
	Input      int64 `json:"input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Details    struct {
		Thinking int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
	Iterations []json.RawMessage `json:"iterations"`
}

func (u usage) meter() meter.Usage {
	return meter.Usage{
		InputTokens: u.Input, OutputTokens: u.Output, CacheReadTokens: u.CacheRead,
		CacheWriteTokens: u.CacheWrite, ReasoningTokens: u.Details.Thinking, Requests: int64(len(u.Iterations)),
	}
}

// normalize turns one stream-json line into zero or more messages, each carrying the raw line.
// Text and thinking come from stream_event deltas; whole assistant messages only add tool_use.
func normalize(raw []byte, now time.Time) (msgs []subagents.StreamMsg, l line, err error) {
	if err = json.Unmarshal(raw, &l); err != nil {
		return nil, l, err
	}
	add := func(m subagents.StreamMsg) {
		m.Timestamp, m.Raw = now, raw
		if m.SessionID == "" {
			m.SessionID = l.SessionID
		}
		msgs = append(msgs, m)
	}
	switch l.Type {
	case "system":
		if !strings.HasPrefix(l.Subtype, "hook_") {
			add(subagents.StreamMsg{Kind: subagents.StreamStatus, Text: l.Subtype})
		}
	case "stream_event":
		d := l.Event.Delta
		if l.Event.Type == "content_block_delta" && d.Type == "text_delta" {
			add(subagents.StreamMsg{Kind: subagents.StreamText, Text: d.Text})
		} else if l.Event.Type == "content_block_delta" && d.Type == "thinking_delta" {
			add(subagents.StreamMsg{Kind: subagents.StreamThinking, Text: d.Thinking})
		}
	case "assistant":
		for _, b := range l.Message.Content {
			if b.Type == "tool_use" {
				add(subagents.StreamMsg{Kind: subagents.StreamToolUse, ToolName: b.Name, Text: string(b.Input)})
			}
		}
	case "user":
		for _, b := range l.Message.Content {
			if b.Type == "tool_result" {
				add(subagents.StreamMsg{Kind: subagents.StreamToolResult, Text: resultText(b.Content)})
			}
		}
	case "result":
		if report := string(l.Structured); report != "" && report != "null" {
			l.Result = report
		}
		if l.Usage != nil {
			u := l.Usage.meter()
			add(subagents.StreamMsg{Kind: subagents.StreamUsage, Usage: &u})
		}
		if l.IsError {
			add(subagents.StreamMsg{Kind: subagents.StreamError, Text: l.Result})
		}
		add(subagents.StreamMsg{Kind: subagents.StreamDone, Text: l.Result})
	}
	return msgs, l, nil
}

// resultText flattens a tool_result content value, a string or an array of {text} parts.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return string(raw)
	}
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
	}
	return b.String()
}
