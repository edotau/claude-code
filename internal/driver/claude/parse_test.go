package claude

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

var parseNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// one normalizes a single stream-json line and fails on a decode error.
func one(t *testing.T, raw string) ([]subagents.StreamMsg, line) {
	t.Helper()
	msgs, l, err := normalize([]byte(raw), parseNow)
	if err != nil {
		t.Fatalf("normalize(%s): %v", raw, err)
	}
	for _, m := range msgs {
		if !m.Timestamp.Equal(parseNow) || string(m.Raw) != raw {
			t.Fatalf("message %+v must carry the line's timestamp and raw bytes", m)
		}
	}
	return msgs, l
}

func kinds(msgs []subagents.StreamMsg) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Kind
	}
	return out
}

func TestNormalizeDeltas(t *testing.T) {
	msgs, _ := one(t, `{"type":"stream_event","session_id":"sess-1","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hel"}}}`)
	if len(msgs) != 1 || msgs[0].Kind != subagents.StreamText || msgs[0].Text != "Hel" || msgs[0].SessionID != "sess-1" {
		t.Fatalf("text delta = %+v", msgs)
	}
	msgs, _ = one(t, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}}`)
	if len(msgs) != 1 || msgs[0].Kind != subagents.StreamThinking || msgs[0].Text != "hmm" {
		t.Fatalf("thinking delta = %+v", msgs)
	}
	// Other stream events, hook chatter and whole assistant text blocks add nothing; text comes from deltas only.
	for _, raw := range []string{
		`{"type":"stream_event","event":{"type":"message_start"}}`,
		`{"type":"system","subtype":"hook_started"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Hello"}]}}`,
		`{"type":"rate_limit_event"}`,
	} {
		if msgs, _ := one(t, raw); len(msgs) != 0 {
			t.Fatalf("normalize(%s) = %+v, want nothing", raw, msgs)
		}
	}
	msgs, _ = one(t, `{"type":"system","subtype":"init","session_id":"sess-1"}`)
	if len(msgs) != 1 || msgs[0].Kind != subagents.StreamStatus || msgs[0].Text != "init" {
		t.Fatalf("system init = %+v", msgs)
	}
}

func TestNormalizeTools(t *testing.T) {
	msgs, _ := one(t, `{"type":"assistant","message":{"content":[{"type":"text","text":"x"},{"type":"tool_use","name":"Read","input":{"path":"a.go"}}]}}`)
	if len(msgs) != 1 || msgs[0].Kind != subagents.StreamToolUse || msgs[0].ToolName != "Read" || msgs[0].Text != `{"path":"a.go"}` {
		t.Fatalf("tool_use = %+v", msgs)
	}
	cases := map[string]string{
		"string content": `{"type":"user","message":{"content":[{"type":"tool_result","content":"file body"}]}}`,
		"text parts":     `{"type":"user","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"file "},{"type":"text","text":"body"}]}]}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			msgs, _ := one(t, raw)
			if len(msgs) != 1 || msgs[0].Kind != subagents.StreamToolResult || msgs[0].Text != "file body" {
				t.Fatalf("tool_result = %+v", msgs)
			}
		})
	}
}

func TestNormalizeResult(t *testing.T) {
	raw := `{"type":"result","subtype":"success","session_id":"sess-9","result":"done.","total_cost_usd":0.0125,` +
		`"usage":{"input_tokens":10,"cache_creation_input_tokens":3,"cache_read_input_tokens":7,"output_tokens":20,` +
		`"output_tokens_details":{"thinking_tokens":5},"iterations":[{},{}]}}`
	msgs, l := one(t, raw)
	if got := strings.Join(kinds(msgs), ","); got != "usage,done" {
		t.Fatalf("result kinds = %s, want usage,done", got)
	}
	want := meter.Usage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 7, CacheWriteTokens: 3, ReasoningTokens: 5, Requests: 2}
	if msgs[0].Usage == nil || *msgs[0].Usage != want {
		t.Fatalf("usage = %+v, want %+v", msgs[0].Usage, want)
	}
	if msgs[1].Text != "done." || msgs[1].SessionID != "sess-9" {
		t.Fatalf("done = %+v", msgs[1])
	}
	if l.TotalCost != 0.0125 || l.SessionID != "sess-9" || l.IsError {
		t.Fatalf("terminal line = %+v", l)
	}

	msgs, l = one(t, `{"type":"result","is_error":true,"api_error_status":429,"result":"slow down"}`)
	if got := strings.Join(kinds(msgs), ","); got != "error,done" || msgs[0].Text != "slow down" {
		t.Fatalf("error result = %+v", msgs)
	}
	if kindFor(l.APIStatus) != status.ErrRateLimit {
		t.Fatalf("kindFor(%d) = %q", l.APIStatus, kindFor(l.APIStatus))
	}
}

// A malformed line is remembered as the parse error but does not stop later lines from streaming.
func TestSessionToleratesMalformedLine(t *testing.T) {
	s := &Session{events: make(chan subagents.StreamMsg, 8)}
	for _, raw := range []string{
		`{"type":"stream_event","session_id":"sess-2","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"a"}}}`,
		`{"type":"stream_event", not json`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"b"}}}`,
		`{"type":"result","result":"ab","usage":{"input_tokens":1,"output_tokens":2}}`,
	} {
		s.handle([]byte(raw))
	}
	close(s.events)
	var got []string
	for m := range s.events {
		got = append(got, m.Kind+":"+m.Text)
	}
	if strings.Join(got, "|") != "text:a|text:b|usage:|done:ab" {
		t.Fatalf("events = %v", got)
	}
	if s.parseErr == nil || !strings.Contains(s.parseErr.Error(), "parse stream line") {
		t.Fatalf("parseErr = %v, want the malformed line recorded", s.parseErr)
	}
	if s.SessionID() != "sess-2" || !s.sawDone || s.text.String() != "ab" {
		t.Fatalf("session state sid=%q sawDone=%v text=%q", s.SessionID(), s.sawDone, s.text.String())
	}
}
