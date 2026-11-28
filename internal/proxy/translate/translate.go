// Package translate converts Anthropic Messages ⇄ OpenAI chat-completions; o-series/gpt-5 get max_completion_tokens.
// Upstream reasoning text is dropped: Claude Code requires a thinking-block signature a foreign model cannot mint.
package translate

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textutil"
)

// newID returns prefix plus a random suffix; tests replace it for stable goldens.
var newID = func(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// block is an Anthropic content block; only the fields the translation reads are decoded.
type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Source    *source         `json:"source"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

type source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

// parseBlocks accepts content as a plain string or a block array.
func parseBlocks(raw json.RawMessage) ([]block, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []block{{Type: "text", Text: s}}, nil
	}
	var bs []block
	err := json.Unmarshal(raw, &bs)
	return bs, err
}

// chatUsage is the chat-completions usage object.
type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
		CacheWrite   int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
}

// SplitCached splits a prompt count into fresh input and cache reads; a cached count outside (0, prompt] is ignored.
func SplitCached(prompt, cached int) (input, cacheRead int) {
	if cached > 0 && cached <= prompt {
		return prompt - cached, cached
	}
	return prompt, 0
}

// split is u's prompt count as fresh input, cache reads and cache writes (the same order as the ledger's split).
func (u *chatUsage) split() (input, cacheRead, cacheWrite int) {
	cached, written := 0, 0
	if d := u.PromptTokensDetails; d != nil {
		cached, written = d.CachedTokens, d.CacheWrite
	}
	input, cacheRead = SplitCached(u.PromptTokens, cached)
	input, cacheWrite = SplitCached(input, written)
	return input, cacheRead, cacheWrite
}

// anthropicUsage maps chat usage; Anthropic's input_tokens excludes cache reads and cache writes.
func anthropicUsage(u *chatUsage) map[string]any {
	out := map[string]any{"input_tokens": 0, "output_tokens": 0}
	if u == nil {
		return out
	}
	in, cacheRead, cacheWrite := u.split()
	if cacheRead > 0 {
		out["cache_read_input_tokens"] = cacheRead
	}
	if cacheWrite > 0 {
		out["cache_creation_input_tokens"] = cacheWrite
	}
	out["input_tokens"] = in
	out["output_tokens"] = u.CompletionTokens
	return out
}

// stopReason maps a finish_reason; Gemini reports "stop" even when tools were called.
func stopReason(finish string, usedTools bool) string {
	switch {
	case finish == "length":
		return "max_tokens"
	case finish == "content_filter": // max_tokens would invite the client to continue a cut the filter made
		return "refusal"
	case usedTools:
		return "tool_use"
	default:
		return "end_turn"
	}
}

// inToolCall is a response/stream tool call; arguments may arrive as a JSON string or a bare object.
type inToolCall struct {
	Index    *int   `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

func argsText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if s[0] == '"' {
		var v string
		if json.Unmarshal(raw, &v) == nil {
			return v
		}
	}
	return s
}

// imageChars approximates an image's token cost (~1500 tokens) in characters.
const imageChars = 6000

// CountTokens answers a Messages count_tokens request with a local estimate (~4 characters per token).
func CountTokens(body []byte) ([]byte, error) {
	var in struct {
		System   json.RawMessage `json:"system"`
		Messages []inMessage     `json:"messages"`
		Tools    json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("translate: count_tokens: %w", err)
	}
	chars, err := contentChars(in.System)
	if err != nil {
		return nil, err
	}
	for _, m := range in.Messages {
		n, err := contentChars(m.Content)
		if err != nil {
			return nil, err
		}
		chars += n
	}
	if string(in.Tools) != "null" {
		chars += len(in.Tools)
	}
	return json.Marshal(map[string]int{"input_tokens": (chars + 3) / 4})
}

func contentChars(raw json.RawMessage) (int, error) {
	blocks, err := parseBlocks(raw)
	if err != nil {
		return 0, fmt.Errorf("translate: count_tokens content: %w", err)
	}
	n := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			n += len(b.Text)
		case "thinking":
			n += len(b.Thinking)
		case "image", "document":
			n += imageChars
		case "tool_use":
			n += len(b.Name) + len(b.Input)
		case "tool_result":
			m, err := contentChars(b.Content)
			if err != nil {
				return 0, err
			}
			n += m
		}
	}
	return n, nil
}

const maxErrorText = 4096

// FromChatError maps an upstream error status/body into an Anthropic error body.
func FromChatError(status int, body []byte) []byte {
	fallback := fmt.Sprintf("upstream error (status %d)", status)
	return ErrorBody(status, cmp.Or(upstreamMessage(body), http.StatusText(status), fallback))
}

// ErrorBody is the Anthropic error envelope Claude Code parses.
func ErrorBody(status int, msg string) []byte {
	out, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errorType(status), "message": msg},
	})
	return out
}

func errorType(status int) string {
	switch {
	case status == 401:
		return "authentication_error"
	case status == 402:
		return "billing_error"
	case status == 403:
		return "permission_error"
	case status == 404:
		return "not_found_error"
	case status == 413:
		return "request_too_large"
	case status == 429:
		return "rate_limit_error"
	case status == 503 || status == 529:
		return "overloaded_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

// upstreamMessage reads OpenAI {error:{message}}, Gemini [{error}], Ollama {error:"…"}, FastAPI {detail}; else body.
func upstreamMessage(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}
	var v any
	if json.Unmarshal(body, &v) == nil {
		if s, ok := v.(string); ok && s != "" { // a bare JSON string body, unquoted
			return s
		}
		if s := structuredMessage(v); s != "" {
			return s
		}
	}
	if len(text) > maxErrorText {
		text = textutil.CutBytes(text, maxErrorText)
	}
	return text
}

// structuredMessage digs a message out of a decoded JSON error body; "" when none is found.
func structuredMessage(v any) string {
	if arr, ok := v.([]any); ok && len(arr) > 0 {
		v = arr[0]
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if e, ok := obj["error"].(map[string]any); ok {
		obj = e
	} else if s, ok := obj["error"].(string); ok && s != "" {
		return s
	}
	for _, k := range []string{"message", "detail"} {
		if s, ok := obj[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// streamErrorStatus reads a numeric or numeric-string error.code from an in-band stream error, defaulting to 500.
func streamErrorStatus(raw json.RawMessage) int {
	var e struct {
		Code any `json:"code"`
	}
	code := 0
	if json.Unmarshal(raw, &e) == nil {
		switch c := e.Code.(type) {
		case float64:
			code = int(c)
		case string:
			code, _ = strconv.Atoi(c)
		}
	}
	if code >= 400 && code < 600 {
		return code
	}
	return http.StatusInternalServerError
}
