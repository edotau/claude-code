package translate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/assets"
)

const webSearchName = "web_search"

// Error codes of a web_search_tool_result_error block.
const (
	SearchUnavailable = "unavailable"
	SearchMaxUses     = "max_uses_exceeded"
	SearchBadInput    = "invalid_tool_input"
)

// WebSearch is a request's web_search server tool: the limits it asks for.
type WebSearch struct {
	MaxUses int
	Allowed []string
	Blocked []string
}

func isWebSearch(t inTool) bool {
	return t.Name == webSearchName && strings.HasPrefix(t.Type, "web_search")
}

// WebSearchOf returns the web_search server tool in an Anthropic request body, or nil.
func WebSearchOf(body []byte) *WebSearch {
	// cheap prefilter: skips a full-body JSON scan per attempt; a \u escape can spell the name, so it must decode
	if !bytes.Contains(body, []byte(webSearchName)) && !bytes.Contains(body, []byte(`\u`)) {
		return nil
	}
	var in struct {
		Tools []inTool `json:"tools"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil
	}
	for _, t := range in.Tools {
		if isWebSearch(t) {
			return &WebSearch{MaxUses: t.MaxUses, Allowed: t.AllowedDomains, Blocked: t.BlockedDomains}
		}
	}
	return nil
}

// webSearchFunction is the function tool a chat upstream sees in place of the server tool.
func webSearchFunction() chatTool {
	return chatTool{Type: "function", Function: toolDef{
		Name:        webSearchName,
		Description: assets.ProxySearchDescription(),
		Parameters:  json.RawMessage(assets.ProxySearchSchema()),
	}}
}

// Call is one tool call in a chat reply.
type Call struct{ ID, Name, Args string }

// Reply is one non-streaming chat reply; a missing call id gets a fresh toolu_ id.
type Reply struct {
	Text    string
	Refusal string
	Calls   []Call
	Finish  string
	Usage   *chatUsage
}

// ParseReply reads a non-streaming chat-completions body; contentText joins a content-part array.
func ParseReply(body []byte) (*Reply, error) {
	var in chatResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("translate: response: %w", err)
	}
	if len(in.Error) > 0 && string(in.Error) != "null" {
		return nil, fmt.Errorf("translate: upstream error: %s", in.Error)
	}
	if len(in.Choices) == 0 {
		return nil, errors.New("translate: response has no choices")
	}
	c := in.Choices[0]
	text, err := contentText(c.Message.Content)
	if err != nil {
		return nil, err
	}
	r := &Reply{Text: text, Refusal: c.Message.Refusal, Finish: c.FinishReason, Usage: in.Usage}
	for _, tc := range c.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = newID("toolu_")
		}
		r.Calls = append(r.Calls, Call{ID: id, Name: tc.Function.Name, Args: argsText(tc.Function.Arguments)})
	}
	return r, nil
}

// SearchQuery is the query a web_search call carries.
func (c Call) SearchQuery() string {
	var a struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal([]byte(c.Args), &a)
	return a.Query
}

// ToolResult answers one tool call by id.
type ToolResult struct {
	ID, Text string
	IsError  bool // the call failed: unavailable, over its limit or bad input
}

// NonStreaming returns a chat body asking for one buffered reply, without the user field Claude chat endpoints reject.
func NonStreaming(chat []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(chat, &top); err != nil {
		return nil, err
	}
	delete(top, "stream")
	delete(top, "stream_options")
	delete(top, "user")
	return json.Marshal(top)
}

// AppendRound adds the assistant turn r and its tool results to a chat body.
func AppendRound(chat []byte, r *Reply, results []ToolResult) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(chat, &top); err != nil {
		return nil, err
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal(top["messages"], &msgs); err != nil {
		return nil, err
	}
	var wireModel string
	_ = json.Unmarshal(top["model"], &wireModel)
	gemini := IsGeminiModel(wireModel)
	turn := chatMessage{Role: "assistant"}
	if r.Text != "" {
		turn.Content = r.Text
	}
	for _, c := range r.Calls {
		args := c.Args
		if args == "" {
			args = "{}"
		}
		tc := chatToolCall{ID: c.ID, Type: "function", Function: chatFunction{Name: c.Name, Arguments: args}}
		if gemini {
			tc.ThoughtSignature = SkipThoughtSignature
		}
		turn.ToolCalls = append(turn.ToolCalls, tc)
	}
	add := []chatMessage{turn}
	for _, res := range results {
		text := res.Text
		if res.IsError { // chat completions has no error flag on a tool message
			text = "error: " + text
		}
		add = append(add, chatMessage{Role: "tool", ToolCallID: res.ID, Content: text})
	}
	for _, m := range add {
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, raw)
	}
	top["messages"], _ = json.Marshal(msgs)
	return json.Marshal(top)
}

// SearchHit is one result the gateway puts in a web_search_tool_result block.
type SearchHit struct{ Title, URL, Snippet string }

// Answer is an Anthropic reply assembled across search rounds.
type Answer struct {
	Model        string
	Content      []map[string]any
	Stop         string
	StopSequence string // the upstream's stop_sequence, relayed with a native reply
	Searches     int
	Advices      int
	in, out      int
	cached       int
	written      int
}

// AddUsage sums one upstream reply's token counts.
func (a *Answer) AddUsage(u *chatUsage) {
	if u == nil {
		return
	}
	in, cr, cw := u.split()
	a.in, a.cached, a.written, a.out = a.in+in, a.cached+cr, a.written+cw, a.out+u.CompletionTokens
}

// AddText appends a text block; empty text adds none.
func (a *Answer) AddText(text string) {
	if text != "" {
		a.Content = append(a.Content, map[string]any{"type": "text", "text": text})
	}
}

// AddCalls appends client tool_use blocks for calls the gateway does not run.
func (a *Answer) AddCalls(calls []Call) {
	for _, c := range calls {
		a.Content = append(a.Content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name,
			"input": toolInput(c.Args)})
	}
}

// AddSearch appends the server_tool_use block and its result; a non-empty errCode makes the result an error block.
func (a *Answer) AddSearch(query string, hits []SearchHit, errCode string) {
	id := newID("srvtoolu_")
	if errCode == "" { // a failure that reached the provider is counted by the caller
		a.Searches++
	}
	result := []map[string]any{}
	for _, h := range hits {
		result = append(result, map[string]any{"type": "web_search_result", "url": h.URL, "title": h.Title,
			"encrypted_content": h.Snippet})
	}
	var content any = result
	if errCode != "" {
		content = map[string]any{"type": "web_search_tool_result_error", "error_code": errCode}
	}
	a.Content = append(a.Content,
		map[string]any{"type": "server_tool_use", "id": id, "name": webSearchName, "input": map[string]any{"query": query}},
		map[string]any{"type": "web_search_tool_result", "tool_use_id": id, "content": content})
}

// End sets the stop reason from the upstream finish_reason and the client tool calls collected.
func (a *Answer) End(finish string) {
	used := false
	for _, b := range a.Content {
		used = used || b["type"] == "tool_use"
	}
	a.Stop = stopReason(finish, used)
}

func (a *Answer) usage() map[string]any {
	u := map[string]any{"input_tokens": a.in, "output_tokens": a.out,
		"server_tool_use": map[string]any{"web_search_requests": a.Searches}}
	if a.cached > 0 {
		u["cache_read_input_tokens"] = a.cached
	}
	if a.written > 0 {
		u["cache_creation_input_tokens"] = a.written
	}
	return u
}

// stopSeq is the stop_sequence field: the matched sequence, else null.
func (a *Answer) stopSeq() any {
	if a.StopSequence == "" {
		return nil
	}
	return a.StopSequence
}

// JSON renders the reply as an Anthropic Messages response.
func (a *Answer) JSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": newID("msg_"), "type": "message", "role": "assistant", "model": a.Model,
		"content": a.Content, "stop_reason": a.Stop, "stop_sequence": a.stopSeq(), "usage": a.usage()})
}

// WriteSSE replays the reply as an Anthropic event stream.
func (a *Answer) WriteSSE(w io.Writer, flush func()) error {
	send := func(typ string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, raw); err == nil && flush != nil {
			flush()
		}
		return err
	}
	start := map[string]any{"id": newID("msg_"), "type": "message", "role": "assistant", "model": a.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": a.in, "output_tokens": 0}}
	if err := send("message_start", map[string]any{"type": "message_start", "message": start}); err != nil {
		return err
	}
	for i, b := range a.Content {
		if err := sendBlock(send, i, b); err != nil {
			return err
		}
	}
	delta := map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": a.Stop, "stop_sequence": a.stopSeq()},
		"usage": a.usage()}
	if err := send("message_delta", delta); err != nil {
		return err
	}
	return send("message_stop", map[string]any{"type": "message_stop"})
}

// sendBlock streams one content block: its start, the body as a single delta where it has one, and its stop.
func sendBlock(send func(string, any) error, i int, b map[string]any) error {
	opening, delta := b, map[string]any(nil)
	var extra []map[string]any // citations_delta events follow a text block's text_delta
	switch b["type"] {
	case "text":
		opening = map[string]any{"type": "text", "text": ""}
		delta = map[string]any{"type": "text_delta", "text": b["text"]}
		extra = citationDeltas(b["citations"])
	case "thinking":
		opening = map[string]any{"type": "thinking", "thinking": ""}
		delta = map[string]any{"type": "thinking_delta", "thinking": b["thinking"]}
		if sig, ok := b["signature"]; ok {
			extra = []map[string]any{{"type": "signature_delta", "signature": sig}}
		}
	case "tool_use", "server_tool_use":
		opening = map[string]any{"type": b["type"], "id": b["id"], "name": b["name"], "input": map[string]any{}}
		raw, _ := json.Marshal(b["input"])
		delta = map[string]any{"type": "input_json_delta", "partial_json": string(raw)}
	}
	if err := send("content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": opening}); err != nil {
		return err
	}
	if delta != nil {
		if err := send("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": delta}); err != nil {
			return err
		}
	}
	for _, d := range extra {
		if err := send("content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": d}); err != nil {
			return err
		}
	}
	return send("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
}

// citationDeltas is one citations_delta per citation of a text block; none for a missing or empty list.
func citationDeltas(citations any) []map[string]any {
	raw, _ := json.Marshal(citations)
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, c := range list {
		out = append(out, map[string]any{"type": "citations_delta", "citation": c})
	}
	return out
}
