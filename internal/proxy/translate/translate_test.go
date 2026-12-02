package translate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/edotau/claude-code/internal/platform/hosttest" // tests refuse real DNS: mock API calls
	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

func init() { newID = func(prefix string) string { return prefix + "test" } }

// jsonEqual compares two JSON documents semantically.
func jsonEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got invalid JSON %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want invalid JSON %q: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("JSON mismatch\n got: %s\nwant: %s", got, want)
	}
}

type toChatCase struct {
	name, model, in, want string
	stream                bool
}

// toChatMessageCases cover system prompts, sampling knobs, tool turns and images.
var toChatMessageCases = []toChatCase{
	{
		name:  "string system and content with sampling knobs",
		model: "deepseek-chat",
		in: `{"model":"claude-x","system":"be brief","max_tokens":100,"temperature":0.5,"top_p":0.9,
			"stop_sequences":["END"],"metadata":{"user_id":"u1"},"unknown":true,
			"messages":[{"role":"user","content":"hi"}]}`,
		want: `{"model":"deepseek-chat","max_tokens":100,"temperature":0.5,"top_p":0.9,"stop":["END"],"user":"u1",
			"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`,
	},
	{
		name:  "system blocks, stream, reasoning model uses max_completion_tokens",
		model: "openai/gpt-5",
		in: `{"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b"}],
			"max_tokens":8,"temperature":1,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"x"},{"type":"text","text":"y"}]}]}`,
		want: `{"model":"openai/gpt-5","max_completion_tokens":8,"stream":true,"stream_options":{"include_usage":true},
			"messages":[{"role":"system","content":"a\n\nb"},{"role":"user","content":"x\n\ny"}]}`,
		stream: true,
	},
	{
		name:  "tool_use and tool_result ordering, thinking dropped",
		model: "m",
		in: `{"max_tokens":1,"messages":[
			{"role":"user","content":"list files"},
			{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"s"},{"type":"text","text":"ok"},
				{"type":"tool_use","id":"t1","name":"ls","input":{"path": "/"}},{"type":"tool_use","id":"t2","name":"pwd","input":{}}]},
			{"role":"user","content":[{"type":"text","text":"also this"},
				{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},
				{"type":"tool_result","tool_use_id":"t2","content":"/home","is_error":false}]},
			{"role":"assistant","content":[{"type":"redacted_thinking","data":"x"}]}]}`,
		want: `{"model":"m","max_tokens":1,"messages":[
			{"role":"user","content":"list files"},
			{"role":"assistant","content":"ok","tool_calls":[
				{"id":"t1","type":"function","function":{"name":"ls","arguments":"{\"path\":\"/\"}"}},
				{"id":"t2","type":"function","function":{"name":"pwd","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"t1","content":"a\nb"},
			{"role":"tool","tool_call_id":"t2","content":"/home"},
			{"role":"user","content":"also this"}]}`,
	},
	{
		name:  "assistant tool call without text has null content",
		model: "m",
		in:    `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":null}]}]}`,
		want:  `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]}]}`,
	},
	{
		name:  "server search and client tool history",
		model: "m",
		in: `{"messages":[{"role":"assistant","content":[
			{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"example"}},
			{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com/","title":"Example","encrypted_content":"Example evidence"}]},
			{"type":"text","text":"Checking evidence"},
			{"type":"tool_use","id":"t1","name":"fetch","input":{"url":"https://example.com/"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"Example page"}]}]}`,
		want: `{"model":"m","messages":[{"role":"assistant","content":"Checking evidence","tool_calls":[
			{"id":"srvtoolu_1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"example\"}"}},
			{"id":"t1","type":"function","function":{"name":"fetch","arguments":"{\"url\":\"https://example.com/\"}"}}]},
			{"role":"tool","tool_call_id":"srvtoolu_1","content":"[{\"type\":\"web_search_result\",\"url\":\"https://example.com/\",\"title\":\"Example\",\"encrypted_content\":\"Example evidence\"}]"},
			{"role":"tool","tool_call_id":"t1","content":"Example page"}]}`,
	},
	{
		name:  "images base64 and url, tool_result image rides the user turn",
		model: "m",
		in: `{"messages":[{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]},
			{"type":"text","text":"look"},
			{"type":"image","source":{"type":"url","url":"https://x/y.jpg"}}]}]}`,
		want: `{"model":"m","messages":[
			{"role":"tool","tool_call_id":"t1","content":""},
			{"role":"user","content":[
				{"type":"image_url","image_url":{"url":"data:image/png;base64,QUJD"}},
				{"type":"text","text":"look"},
				{"type":"image_url","image_url":{"url":"https://x/y.jpg"}}]}]}`,
	},
}

// toChatToolCases cover tool definitions and tool_choice mapping.
var toChatToolCases = []toChatCase{
	{
		name:  "tools, web_search becomes a function, tool_choice any",
		model: "m",
		in: `{"messages":[],"tools":[{"name":"f","description":"d","input_schema":{"type":"object","properties":{"a":{"type":"string"}}}},
			{"type":"web_search_20250305","name":"web_search"},{"name":"g"}],"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`,
		want: `{"model":"m","messages":null,"tool_choice":"required","parallel_tool_calls":false,"tools":[
			{"type":"function","function":{"name":"f","description":"d","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}},
			{"type":"function","function":{"name":"web_search","description":"Search the web for current information; returns result titles, urls and snippets.","parameters":{"type":"object","properties":{"query":{"type":"string","description":"the search query"}},"required":["query"]}}},
			{"type":"function","function":{"name":"g","parameters":{"type":"object","properties":{}}}}]}`,
	},
	{
		name:  "tool_choice tool",
		model: "m",
		in:    `{"messages":[],"tools":[{"name":"f","input_schema":{"type":"object"}}],"tool_choice":{"type":"tool","name":"f"}}`,
		want: `{"model":"m","messages":null,"tool_choice":{"type":"function","function":{"name":"f"}},
			"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`,
	},
	{
		name:  "tool_choice none",
		model: "m",
		in:    `{"messages":[],"tools":[{"name":"f","input_schema":{}}],"tool_choice":{"type":"none"}}`,
		want:  `{"model":"m","messages":null,"tool_choice":"none","tools":[{"type":"function","function":{"name":"f","parameters":{}}}]}`,
	},
	{
		name:  "tool_choice without tools",
		model: "m",
		in:    `{"messages":[],"tool_choice":{"type":"auto"}}`,
		want:  `{"model":"m","messages":null}`,
	},
}

func runToChatCases(t *testing.T, tests []toChatCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, stream, err := ToChatRequest([]byte(tt.in), tt.model)
			if err != nil {
				t.Fatal(err)
			}
			if stream != tt.stream {
				t.Errorf("stream = %v, want %v", stream, tt.stream)
			}
			jsonEqual(t, out, tt.want)
		})
	}
}

func TestToChatRequest(t *testing.T) {
	t.Parallel()
	t.Run("messages", func(t *testing.T) { runToChatCases(t, toChatMessageCases) })
	t.Run("tools", func(t *testing.T) { runToChatCases(t, toChatToolCases) })
	t.Run("invalid JSON", func(t *testing.T) {
		if _, _, err := ToChatRequest([]byte(`{`), "m"); err == nil {
			t.Error("invalid JSON: want error")
		}
	})
}

func TestToChatRequestMalformedToolResult(t *testing.T) {
	t.Parallel()
	in := `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":{"x":1}}]}]}`
	_, _, err := ToChatRequest([]byte(in), "m")
	if err == nil || !strings.Contains(err.Error(), "tool_result t1") {
		t.Fatalf("err = %v, want error naming tool_result t1", err)
	}
}

var fromChatCases = []struct{ name, in, want string }{
	{
		name: "text with cached usage",
		in: `{"id":"x","choices":[{"message":{"role":"assistant","content":"hello","reasoning_content":"secret"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"end_turn","stop_sequence":null,
			"content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":6,"output_tokens":3,"cache_read_input_tokens":4}}`,
	},
	{
		name: "tool calls with invalid and object arguments",
		in: `{"choices":[{"message":{"content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"a","arguments":"{\"x\":1}"}},
			{"id":"","type":"function","function":{"name":"b","arguments":"{oops"}},
			{"id":"call_3","type":"function","function":{"name":"c","arguments":{"y":2}}},
			{"id":"call_4","type":"function","function":{"name":"d","arguments":""}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":1,"completion_tokens":2}}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"tool_use","stop_sequence":null,
			"content":[
				{"type":"tool_use","id":"call_1","name":"a","input":{"x":1}},
				{"type":"tool_use","id":"toolu_test","name":"b","input":{"_raw_arguments":"{oops"}},
				{"type":"tool_use","id":"call_3","name":"c","input":{"y":2}},
				{"type":"tool_use","id":"call_4","name":"d","input":{}}],
			"usage":{"input_tokens":1,"output_tokens":2}}`,
	},
	{
		name: "gemini stop with tool calls maps to tool_use",
		in:   `{"choices":[{"message":{"content":"","tool_calls":[{"id":"c","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"stop"}]}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"tool_use","stop_sequence":null,
			"content":[{"type":"tool_use","id":"c","name":"f","input":{}}],"usage":{"input_tokens":0,"output_tokens":0}}`,
	},
	{
		name: "length and content parts",
		in:   `{"choices":[{"message":{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]},"finish_reason":"length"}]}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"max_tokens","stop_sequence":null,
			"content":[{"type":"text","text":"ab"}],"usage":{"input_tokens":0,"output_tokens":0}}`,
	},
	{
		name: "cache writes leave input_tokens and are reported as cache creation",
		in: `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":5,
			"prompt_tokens_details":{"cached_tokens":100,"cache_write_tokens":300}}}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"end_turn","stop_sequence":null,
			"content":[{"type":"text","text":"ok"}],
			"usage":{"input_tokens":600,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":300}}`,
	},
	{
		name: "content_filter with refusal",
		in:   `{"choices":[{"message":{"content":null,"refusal":"no"},"finish_reason":"content_filter"}]}`,
		want: `{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","stop_reason":"refusal","stop_sequence":null,
			"content":[{"type":"text","text":"no"}],"usage":{"input_tokens":0,"output_tokens":0}}`,
	},
}

func TestFromChatResponse(t *testing.T) {
	t.Parallel()
	for _, tt := range fromChatCases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := FromChatResponse([]byte(tt.in), "claude-client")
			if err != nil {
				t.Fatal(err)
			}
			jsonEqual(t, out, tt.want)
		})
	}
}

func TestFromChatResponseInvalid(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{`{`, `{"choices":[]}`, `{"error":{"message":"x"}}`} {
		if _, err := FromChatResponse([]byte(bad), "m"); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

// parseSSE splits Anthropic SSE output into "event <json>" strings.
func parseSSE(t *testing.T, out string) []string {
	t.Helper()
	if out == "" {
		return nil
	}
	if !strings.HasSuffix(out, "\n\n") {
		t.Fatalf("output does not end with a blank line: %q", out)
	}
	var events []string
	for frame := range strings.SplitSeq(strings.TrimSuffix(out, "\n\n"), "\n\n") {
		lines := strings.Split(frame, "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("bad frame %q", frame)
		}
		typ := strings.TrimPrefix(lines[0], "event: ")
		data := strings.TrimPrefix(lines[1], "data: ")
		var v map[string]any
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatalf("bad data %q: %v", data, err)
		}
		if v["type"] != typ {
			t.Errorf("event %q carries type %v", typ, v["type"])
		}
		events = append(events, typ+" "+data)
	}
	return events
}

func eventsEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d events, want %d\n got: %s\nwant: %s", len(got), len(want), strings.Join(got, "\n"),
			strings.Join(want, "\n"))
	}
	for i := range got {
		gt, gd, _ := strings.Cut(got[i], " ")
		wt, wd, _ := strings.Cut(want[i], " ")
		if gt != wt {
			t.Errorf("event %d: type %q, want %q", i, gt, wt)
			continue
		}
		jsonEqual(t, []byte(gd), wd)
	}
}

const msgStart = `message_start {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-client","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}}`

const textStream = ": keepalive\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"thinking...\"}}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\r\n\r\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
	"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":2}}\n\n" +
	"data: [DONE]\n\n"

var textEvents = []string{
	msgStart,
	`content_block_start {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
	`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
	`content_block_stop {"type":"content_block_stop","index":0}`,
	`message_delta {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":12,"output_tokens":2}}`,
	`message_stop {"type":"message_stop"}`,
}

type streamCase struct {
	name   string
	in     string
	reader func(io.Reader) io.Reader
	want   []string
}

// textStreamCases cover plain text streams, including chunked reads.
var textStreamCases = []streamCase{
	{name: "text only with usage chunk", in: textStream, want: textEvents},
	{name: "one byte per read splits lines", in: textStream, reader: iotest.OneByteReader, want: textEvents},
	{name: "half reads", in: textStream, reader: iotest.HalfReader, want: textEvents},
}

// toolStreamCases cover fragmented and Gemini-style tool-call streams.
var toolStreamCases = []streamCase{
	{
		name: "text then two parallel tool calls with fragmented args, no DONE",
		in: `data: {"choices":[{"delta":{"content":"Checking"}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"ls","arguments":""}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"pa"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"/\"}"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"pwd","arguments":"{"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n",
		want: []string{
			msgStart,
			`content_block_start {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Checking"}}`,
			`content_block_stop {"type":"content_block_stop","index":0}`,
			`content_block_start {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_a","name":"ls","input":{}}}`,
			`content_block_delta {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"pa"}}`,
			`content_block_delta {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"th\":\"/\"}"}}`,
			`content_block_start {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_b","name":"pwd","input":{}}}`,
			`content_block_delta {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{"}}`,
			`content_block_delta {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"}"}}`,
			`content_block_stop {"type":"content_block_stop","index":1}`,
			`content_block_stop {"type":"content_block_stop","index":2}`,
			`message_delta {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":0}}`,
			`message_stop {"type":"message_stop"}`,
		},
	},
	{
		name: "gemini style: no index, whole args, finish stop, name after args buffered",
		in: `data: {"choices":[{"delta":{"tool_calls":[{"id":"g1","function":{"name":"f","arguments":"{\"a\":1}"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"id":"g2","function":{"arguments":"{}"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"id":"g2","function":{"name":"g"}}]},"finish_reason":"stop"}]}` + "\n\n",
		want: []string{
			msgStart,
			`content_block_start {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"g1","name":"f","input":{}}}`,
			`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
			`content_block_start {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"g2","name":"g","input":{}}}`,
			`content_block_delta {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`content_block_stop {"type":"content_block_stop","index":0}`,
			`content_block_stop {"type":"content_block_stop","index":1}`,
			`message_delta {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":0}}`,
			`message_stop {"type":"message_stop"}`,
		},
	},
}

// edgeStreamCases cover empty streams and finish reasons.
var edgeStreamCases = []streamCase{
	{
		name: "empty stream with [DONE] still closes",
		in:   ": ping\n\ndata: [DONE]\n\n",
		want: []string{
			msgStart,
			`message_delta {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":0}}`,
			`message_stop {"type":"message_stop"}`,
		},
	},
	{
		name: "length",
		in:   `data: {"choices":[{"delta":{"content":"x"},"finish_reason":"length"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\ndata: {\"ignored\":true}\n\n",
		want: []string{
			msgStart,
			`content_block_start {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"x"}}`,
			`content_block_stop {"type":"content_block_stop","index":0}`,
			`message_delta {"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"input_tokens":5,"output_tokens":1}}`,
			`message_stop {"type":"message_stop"}`,
		},
	},
}

func runStreamCases(t *testing.T, tests []streamCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var r io.Reader = strings.NewReader(tt.in)
			if tt.reader != nil {
				r = tt.reader(r)
			}
			var buf strings.Builder
			flushes := 0
			if err := StreamChat(&buf, func() { flushes++ }, r, "claude-client"); err != nil {
				t.Fatal(err)
			}
			got := parseSSE(t, buf.String())
			eventsEqual(t, got, tt.want)
			if flushes != len(got) {
				t.Errorf("flushes = %d, want one per event (%d)", flushes, len(got))
			}
		})
	}
}

func TestStreamChat(t *testing.T) {
	t.Parallel()
	t.Run("text", func(t *testing.T) { runStreamCases(t, textStreamCases) })
	t.Run("tools", func(t *testing.T) { runStreamCases(t, toolStreamCases) })
	t.Run("edges", func(t *testing.T) { runStreamCases(t, edgeStreamCases) })
}

func TestStreamChatErrors(t *testing.T) {
	t.Parallel()
	t.Run("in-band upstream error", func(t *testing.T) {
		in := `data: {"choices":[{"delta":{"content":"a"}}]}` + "\n\n" +
			`data: {"error":{"message":"quota exceeded","code":429}}` + "\n\n"
		var buf strings.Builder
		err := StreamChat(&buf, nil, strings.NewReader(in), "claude-client")
		if err == nil || !strings.Contains(err.Error(), "upstream stream error") {
			t.Fatalf("err = %v, want an upstream stream error", err)
		}
		got := parseSSE(t, buf.String())
		last := got[len(got)-1]
		if !strings.HasPrefix(last, "error ") {
			t.Fatalf("last event %q, want error", last)
		}
		jsonEqual(t, []byte(strings.TrimPrefix(last, "error ")),
			`{"type":"error","error":{"type":"rate_limit_error","message":"quota exceeded"}}`)
	})
	t.Run("read error before output writes nothing", func(t *testing.T) {
		var buf strings.Builder
		err := StreamChat(&buf, nil, iotest.ErrReader(io.ErrUnexpectedEOF), "m")
		if err == nil || buf.Len() != 0 {
			t.Fatalf("err = %v, output %q; want error and no output", err, buf.String())
		}
	})
	t.Run("read error mid-stream emits error event", func(t *testing.T) {
		r := io.MultiReader(strings.NewReader(`data: {"choices":[{"delta":{"content":"a"}}]}`+"\n\n"),
			iotest.ErrReader(io.ErrUnexpectedEOF))
		var buf strings.Builder
		if err := StreamChat(&buf, nil, r, "m"); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v", err)
		}
		got := parseSSE(t, buf.String())
		if !strings.HasPrefix(got[len(got)-1], "error ") {
			t.Fatalf("last event %q, want error", got[len(got)-1])
		}
	})
	t.Run("malformed chunk", func(t *testing.T) {
		var buf strings.Builder
		if err := StreamChat(&buf, nil, strings.NewReader("data: {nope\n\n"), "m"); err == nil {
			t.Fatal("want error")
		}
		if got := parseSSE(t, buf.String()); len(got) != 1 || !strings.HasPrefix(got[0], "error ") {
			t.Fatalf("events %v, want one error", got)
		}
	})
}

// An in-band error on the first frame writes nothing, so the proxy can still serve the next row.
func TestStreamChatErrorBeforeOutputWritesNothing(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	in := `data: {"error":{"message":"quota exceeded","code":429}}` + "\n\n"
	err := StreamChat(&buf, nil, strings.NewReader(in), "claude-client")
	if err == nil || !strings.Contains(err.Error(), "upstream stream error") || buf.Len() != 0 {
		t.Fatalf("err = %v, wrote %q; want an upstream stream error and no output", err, buf.String())
	}
}

func TestFromChatError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status   int
		body     string
		wantType string
		wantMsg  string
	}{
		{400, `{"error":{"message":"bad field","type":"invalid_request_error"}}`, "invalid_request_error", "bad field"},
		{
			401,
			`[{"error":{"code":401,"message":"API key not valid","status":"UNAUTHENTICATED"}}]`,
			"authentication_error",
			"API key not valid",
		},
		{403, `{"error":"forbidden model"}`, "permission_error", "forbidden model"},
		{404, `{"detail":"no route"}`, "not_found_error", "no route"},
		{413, ``, "request_too_large", "Request Entity Too Large"},
		{429, `slow down`, "rate_limit_error", "slow down"},
		{500, `<html>boom</html>`, "api_error", "<html>boom</html>"},
		{503, `{}`, "overloaded_error", "{}"},
		{529, `{"message":"busy"}`, "overloaded_error", "busy"},
		{422, `{"error":{"message":"unprocessable"}}`, "invalid_request_error", "unprocessable"},
	}
	for _, tt := range tests {
		got := FromChatError(tt.status, []byte(tt.body))
		want, _ := json.Marshal(
			map[string]any{"type": "error", "error": map[string]string{"type": tt.wantType, "message": tt.wantMsg}},
		)
		jsonEqual(t, got, string(want))
	}
}

func TestErrorBodyBillingError(t *testing.T) {
	t.Parallel()
	jsonEqual(t, ErrorBody(402, "spend cap reached"),
		`{"type":"error","error":{"type":"billing_error","message":"spend cap reached"}}`)
	jsonEqual(t, FromChatError(402, []byte(`{"error":{"message":"payment required"}}`)),
		`{"type":"error","error":{"type":"billing_error","message":"payment required"}}`)
}

func TestCountTokens(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in string
		want     int
	}{
		{"string content", `{"system":"12345678","messages":[{"role":"user","content":"abcd"}]}`, 3},
		{
			"blocks, tools, image",
			`{"messages":[{"role":"user","content":[{"type":"text","text":"abcd"},{"type":"image","source":{}},
			{"type":"tool_result","tool_use_id":"x","content":[{"type":"text","text":"abcd"}]}]}],"tools":[{"name":"f"}]}`,
			(8 + imageChars + len(`[{"name":"f"}]`) + 3) / 4,
		},
		{"empty", `{"messages":[]}`, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := CountTokens([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			want, _ := json.Marshal(map[string]int{"input_tokens": tt.want})
			jsonEqual(t, out, string(want))
		})
	}
	if _, err := CountTokens([]byte(`nope`)); err == nil {
		t.Error("invalid JSON: want error")
	}
}

const streamReq = `{"model":"x","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`

// Gemini rejects stream_options; other models keep include_usage.
func TestToChatRequestStreamOptionsGemini(t *testing.T) {
	t.Parallel()
	out, _, err := ToChatRequest([]byte(streamReq), "databricks-gemini-3-8-flash")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "stream_options") || !strings.Contains(string(out), `"stream":true`) {
		t.Errorf("gemini body = %s, want stream without stream_options", out)
	}
	out, _, err = ToChatRequest([]byte(streamReq), "databricks-claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"stream_options":{"include_usage":true}`) {
		t.Errorf("non-gemini body = %s, want include_usage", out)
	}
}

// Gemini rejects OpenAI's user field in generation_config; other models keep metadata.user_id.
func TestToChatRequestUserOmittedForGemini(t *testing.T) {
	t.Parallel()
	const req = `{"model":"x","max_tokens":8,"metadata":{"user_id":"u1"},"messages":[{"role":"user","content":"hi"}]}`
	out, _, err := ToChatRequest([]byte(req), "databricks-gemini-4-argon")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"user":`) {
		t.Errorf("gemini body = %s, want user omitted", out)
	}
	out, _, err = ToChatRequest([]byte(req), "databricks-claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"user":"u1"`) {
		t.Errorf("non-gemini body = %s, want user kept", out)
	}
}

// advisor_20260301 translates to a chat function tool, and AppendRound stamps Gemini's thoughtSignature.
func TestToChatRequestAdvisorAndGeminiAppendRound(t *testing.T) {
	t.Parallel()
	const req = `{"model":"x","max_tokens":8,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-fable-5-2"}],"messages":[{"role":"user","content":"hi"}]}`
	out, _, err := ToChatRequest([]byte(req), "databricks-gemini-4-argon")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"name":"advisor"`) || !strings.Contains(string(out), `"type":"function"`) {
		t.Fatalf("translated tools missing advisor function: %s", out)
	}
	next, err := AppendRound(out, &Reply{Calls: []Call{{ID: "c1", Name: "advisor", Args: "{}"}}}, []ToolResult{{ID: "c1", Text: "plan"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(next), `"thoughtSignature":"skip_thought_signature_validator"`) {
		t.Errorf("gemini AppendRound missing thoughtSignature: %s", next)
	}
}

// Gemini rejects arrays without an items schema (bare arrays, prefixItems, or Draft-7 tuple items).
func TestGeminiSchemaSynthesizesArrayItems(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, wantSub string
	}{
		{"bare nested array", `{"type":"object","properties":{"where":{"type":"array","items":{"type":"array"}}}}`, `"items":{"type":"string"}`},
		{"prefixItems tuple", `{"type":"array","items":{"type":"array","prefixItems":[{"type":"string"},{"type":"number"},{}]}}`, `"anyOf":[{"type":"string"},{"type":"number"}]`},
		{"draft7 tuple items", `{"type":"array","items":[{"type":"string"},{"type":"boolean"}]}`, `"anyOf":[{"type":"string"},{"type":"boolean"}]`},
	}
	for _, c := range cases {
		out, changed := GeminiSchema(json.RawMessage(c.in))
		if !changed || !strings.Contains(string(out), c.wantSub) || strings.Contains(string(out), "prefixItems") {
			t.Errorf("%s: changed=%v out=%s, want %s", c.name, changed, out, c.wantSub)
		}
	}
}

const toolReplay = `{"model":"x","max_tokens":8,"messages":[{"role":"user","content":"w?"},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"f","input":{"c":1}},{"type":"tool_use","id":"b","name":"g","input":{}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"ok"},{"type":"tool_result","tool_use_id":"b","content":"ok"}]}]}`

// Replayed tool calls carry Gemini's validator-bypass thoughtSignature, and only for Gemini.
func TestToChatRequestToolCallThoughtSignature(t *testing.T) {
	t.Parallel()
	out, _, err := ToChatRequest([]byte(toolReplay), "databricks-gemini-3-8-flash")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), `"thoughtSignature":"skip_thought_signature_validator"`); n != 2 {
		t.Errorf("gemini signatures = %d in %s, want 2", n, out)
	}
	out, _, err = ToChatRequest([]byte(toolReplay), "databricks-claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "thoughtSignature") {
		t.Errorf("non-gemini body carries thoughtSignature: %s", out)
	}
}

// delta.content as an array of parts (Databricks Gemini) streams its text; reasoning-only and null do not error.
func TestStreamChatArrayDeltaContent(t *testing.T) {
	t.Parallel()
	run := func(in string) (string, error) {
		var buf strings.Builder
		err := StreamChat(&buf, nil, strings.NewReader(in), "m")
		return buf.String(), err
	}
	out, err := run(
		`data: {"choices":[{"delta":{"content":[{"type":"text","text":"hel"},{"type":"text","text":"lo"}],"role":"assistant"}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n",
	)
	if err != nil || !strings.Contains(out, `"text":"hello"`) {
		t.Fatalf("array content: err=%v out=%s", err, out)
	}
	for name, delta := range map[string]string{
		"reasoning-only": `{"content":[{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}],"role":"assistant"}`,
		"null":           `{"content":null}`,
	} {
		in := `data: {"choices":[{"delta":` + delta + `}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		if out, err := run(in); err != nil || !strings.Contains(out, `"text":"ok"`) {
			t.Errorf("%s: err=%v out=%s", name, err, out)
		}
	}
}

func TestReasoningFamilyBody(t *testing.T) {
	t.Parallel()
	in := `{"max_tokens":8,"temperature":1,"top_p":0.5,"messages":[{"role":"user","content":"x"}]}`
	for model, reasoning := range map[string]bool{
		"gpt-6-luna": true, "databricks-gpt-6-1-sol": true, "openai/gpt-5": true, "o3": true, "gpt-oss-120b": false, "deepseek-chat": false,
	} {
		out, _, err := ToChatRequest([]byte(in), model)
		if err != nil {
			t.Fatal(err)
		}
		s := string(out)
		if got := strings.Contains(s, "max_completion_tokens"); got != reasoning {
			t.Errorf("%s: max_completion_tokens present=%v want %v: %s", model, got, reasoning, s)
		}
		if got := strings.Contains(s, "temperature") || strings.Contains(s, "top_p"); got == reasoning {
			t.Errorf("%s: sampling params present=%v with reasoning=%v: %s", model, got, reasoning, s)
		}
	}
}

// BenchmarkStream drives StreamChat over a real NVIDIA chat SSE capture (testdata/stream_openai.sse), tools and [DONE].
func BenchmarkStream(b *testing.B) {
	raw, err := os.ReadFile("testdata/stream_openai.sse")
	if err != nil {
		b.Fatal(err)
	}
	// Correctness check once, outside the timed loop: StreamChat must still produce non-empty, error-free output.
	var golden bytes.Buffer
	if err := StreamChat(&golden, nil, bytes.NewReader(raw), "bench-model"); err != nil {
		b.Fatalf("StreamChat: %v", err)
	}
	if golden.Len() == 0 {
		b.Fatal("StreamChat produced no output")
	}
	sum := sha256.Sum256(golden.Bytes())
	b.Logf("output sha256: %s (%d bytes)", hex.EncodeToString(sum[:]), golden.Len())

	b.ReportAllocs()
	for b.Loop() {
		if err := StreamChat(io.Discard, nil, bytes.NewReader(raw), "bench-model"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestToChatRequestToolResultIsErrorMarked(t *testing.T) {
	t.Parallel()
	in := `{"messages":[{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"t1","content":"command failed","is_error":true},
		{"type":"tool_result","tool_use_id":"t2","content":"ok","is_error":false}]}]}`
	out, _, err := ToChatRequest([]byte(in), "m")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `"[tool error] command failed"`) {
		t.Errorf("failed tool result not marked: %s", s)
	}
	if strings.Contains(s, "[tool error] ok") {
		t.Errorf("successful tool result marked as error: %s", s)
	}
}

func TestChatToolChoice(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
		ok       bool
	}{
		{`null`, `null`, false},
		{`"validated"`, `"auto"`, true},
		{`"required"`, `"required"`, false},
		{`{"type":"any"}`, `"required"`, true},
		{`{"type":"tool","name":"f"}`, `{"type":"function","function":{"name":"f"}}`, true},
	}
	for _, c := range cases {
		got, ok := ChatToolChoice(json.RawMessage(c.in))
		if ok != c.ok {
			t.Fatalf("%s: ok = %v, want %v", c.in, ok, c.ok)
		}
		jsonEqual(t, got, c.want)
	}
}

func TestStreamChatInterleavedToolArgs(t *testing.T) {
	t.Parallel()
	in := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":""}},` +
		`{"index":1,"id":"b","function":{"name":"g","arguments":""}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"x\":"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{}"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	var buf strings.Builder
	if err := StreamChat(&buf, nil, strings.NewReader(in), "claude-client"); err != nil {
		t.Fatalf("interleaved tool arguments: %v", err)
	}
	eventsEqual(t, parseSSE(t, buf.String()), []string{
		msgStart,
		`content_block_start {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"a","name":"f","input":{}}}`,
		`content_block_start {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"b","name":"g","input":{}}}`,
		`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":"}}`,
		`content_block_delta {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
		`content_block_delta {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`content_block_stop {"type":"content_block_stop","index":0}`,
		`content_block_stop {"type":"content_block_stop","index":1}`,
		`message_delta {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":0}}`,
		`message_stop {"type":"message_stop"}`,
	})
}

func TestFromChatResponseMalformedContent(t *testing.T) {
	t.Parallel()
	in := `{"choices":[{"message":{"content":{"text":"hello"}},"finish_reason":"stop"}]}`
	out, err := FromChatResponse([]byte(in), "m")
	if err == nil || !strings.Contains(err.Error(), "translate: message content:") {
		t.Fatalf("malformed response content: got output %s, err %v; want content decode error", out, err)
	}
	if len(out) != 0 {
		t.Fatalf("malformed response content returned successful output: %s", out)
	}
}

func TestCountTokensMalformedContent(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"message":     `{"model":"m","messages":[{"role":"user","content":{"text":"hello"}}]}`,
		"system":      `{"model":"m","system":{"text":"hello"},"messages":[]}`,
		"tool result": `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":{"text":"hello"}}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := CountTokens([]byte(in))
			if err == nil || !strings.Contains(err.Error(), "translate: count_tokens content:") {
				t.Fatalf("malformed token-count content: got output %s, err %v; want content decode error", out, err)
			}
			if len(out) != 0 {
				t.Fatalf("malformed token-count content returned successful output: %s", out)
			}
		})
	}
}

func TestMain(m *testing.M) { os.Exit(hosttest.Main(m)) }

// The per-session billing-header system block must not reach the chat system message, or prefix caches miss.
func TestToChatRequestDropsBillingHeader(t *testing.T) {
	t.Parallel()
	const real = "You are Claude Code, an interactive agent."
	sysOf := func(suffix string) string {
		body := `{"model":"x","max_tokens":8,"system":[` +
			`{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.323.` + suffix + `; cc_entrypoint=cli;"},` +
			`{"type":"text","text":"` + real + `","cache_control":{"type":"ephemeral"}}],` +
			`"messages":[{"role":"user","content":"hi"}]}`
		out, _, err := ToChatRequest([]byte(body), "gpt-5")
		if err != nil {
			t.Fatal(err)
		}
		var req struct {
			Messages []chatMessage `json:"messages"`
		}
		if err := json.Unmarshal(out, &req); err != nil {
			t.Fatal(err)
		}
		return req.Messages[0].Content.(string)
	}
	a, b := sysOf("c04"), sysOf("88a")
	if a != b || !strings.HasPrefix(a, real) {
		t.Errorf("system messages differ or lead with the billing line:\n%q\n%q", a, b)
	}
}

func BenchmarkCountTokens(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := CountTokens(benchMessagesBody); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAnswerSSECitationsAndStopSequence(t *testing.T) {
	t.Parallel()
	a := &Answer{Model: "m", Stop: "stop_sequence", StopSequence: "END", Content: []map[string]any{
		{"type": "text", "text": "hi", "citations": []any{map[string]any{"type": "web_search_result_location", "url": "https://e.com"}}}}}
	var buf bytes.Buffer
	if err := a.WriteSSE(&buf, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	d, c := strings.Index(out, `"text_delta"`), strings.Index(out, `{"citation":{"type":"web_search_result_location"`)
	if d < 0 || c < d || !strings.Contains(out, `"type":"citations_delta"`) || !strings.Contains(out, `"stop_sequence":"END"`) {
		t.Errorf("stream lacks citations_delta after text_delta or stop_sequence: %s", out)
	}
}

func TestAnswerSSEThinkingStreamsDeltas(t *testing.T) {
	t.Parallel()
	a := &Answer{Model: "m", Stop: "end_turn", Content: []map[string]any{
		{"type": "thinking", "thinking": "hmm", "signature": "sig"}, {"type": "redacted_thinking", "data": "x"}}}
	var buf bytes.Buffer
	if err := a.WriteSSE(&buf, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	// encoding/json sorts map keys, so each object reads in key order
	s := strings.Index(out, `{"thinking":"","type":"thinking"}`)
	d := strings.Index(out, `{"thinking":"hmm","type":"thinking_delta"}`)
	g := strings.Index(out, `{"signature":"sig","type":"signature_delta"}`)
	if s < 0 || d < s || g < d || !strings.Contains(out, `"content_block":{"data":"x","type":"redacted_thinking"}`) {
		t.Errorf("thinking not streamed as start, thinking_delta, signature_delta: %s", out)
	}
}

func TestAppendRoundPrefixesErrorResults(t *testing.T) {
	t.Parallel()
	out, err := AppendRound([]byte(`{"messages":[]}`), &Reply{}, []ToolResult{{ID: "u1", Text: "boom", IsError: true}, {ID: "u2", Text: "ok"}})
	if err != nil || !strings.Contains(string(out), `"error: boom"`) || !strings.Contains(string(out), `"ok"`) {
		t.Errorf("error result not prefixed: %s %v", out, err)
	}
}
