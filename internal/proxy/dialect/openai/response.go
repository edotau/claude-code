package openai

import (
	"encoding/json"
	"errors"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type usage struct {
	Input  int64 `json:"prompt_tokens"`
	Output int64 `json:"completion_tokens"`
	Total  int64 `json:"total_tokens"`
	Prompt struct {
		Cached int64 `json:"cached_tokens"`
		Write  int64 `json:"cache_write_tokens,omitempty"`
	} `json:"prompt_tokens_details"`
	Completion struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u usage) neutral() meter.Usage {
	return meter.Usage{InputTokens: max(0, u.Input-u.Prompt.Cached-u.Prompt.Write), OutputTokens: u.Output,
		CacheReadTokens: u.Prompt.Cached, CacheWriteTokens: u.Prompt.Write, ReasoningTokens: u.Completion.Reasoning}
}
func usageOf(u meter.Usage) usage {
	v := usage{Input: u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens, Output: u.OutputTokens, Total: u.TotalTokens()}
	v.Prompt.Cached = u.CacheReadTokens
	v.Prompt.Write = u.CacheWriteTokens
	v.Completion.Reasoning = u.ReasoningTokens
	return v
}

type response struct {
	ID      string        `json:"id"`
	Model   route.ModelID `json:"model"`
	Choices []struct {
		Index   int    `json:"index"`
		Message turn   `json:"message"`
		Delta   turn   `json:"delta"`
		Finish  string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage          `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (*Codec) DecodeResponse(raw []byte) (resp msg.Response, rep loss.Report, err error) {
	var r response
	if _, err = shared.Parse(raw); err != nil {
		return resp, rep, err
	}
	if err = json.Unmarshal(raw, &r); err != nil {
		return resp, rep, err
	}
	if len(r.Choices) == 0 {
		return resp, rep, errors.New("chat response has no choices")
	}
	m, err := decodeTurn(r.Choices[0].Message, &rep)
	if err != nil {
		return resp, rep, err
	}
	resp = msg.Response{ID: r.ID, Model: r.Model, Parts: m.Parts, StopReason: decodeStop(r.Choices[0].Finish, m.Parts), Raw: shared.Capture(wire, raw, r)}
	if r.Usage != nil {
		resp.Usage = r.Usage.neutral()
	}
	if r.Choices[0].Message.Refusal != "" {
		resp.StopReason = msg.StopContentFilter
	}
	if len(r.Choices) > 1 {
		shared.Note(&rep, wire, "choices[1:]", loss.Dropped, "neutral response represents one candidate")
	}
	shared.Unknown(raw, wire, "response", &rep, "id", "model", "choices", "usage", "object", "created")
	return resp, rep, nil
}

func (*Codec) EncodeResponse(resp msg.Response) ([]byte, loss.Report, error) {
	var rep loss.Report
	shared.RawLosses(resp.Raw, wire, "response", &rep)
	turns := encodeTurn(msg.Message{Role: msg.RoleAssistant, Parts: resp.Parts}, &rep)
	if len(turns) > 1 {
		shared.Note(&rep, wire, "response.tool_results", loss.Dropped, "chat response has one assistant message")
	}
	o := map[string]any{"id": resp.ID, "model": resp.Model, "object": "chat.completion", "created": 0,
		"choices": []any{map[string]any{"index": 0, "message": turns[0], "finish_reason": encodeStop(resp.StopReason, &rep)}}, "usage": usageOf(resp.Usage)}
	b, err := json.Marshal(o)
	return b, rep, err
}

func decodeStop(s string, parts []msg.ContentPart) msg.StopReason {
	switch s {
	case "length":
		return msg.StopMaxTokens
	case "content_filter":
		return msg.StopContentFilter
	case "tool_calls", "function_call":
		return msg.StopToolUse
	case "error":
		return msg.StopError
	}
	for _, p := range parts {
		if p.Kind == msg.PartToolCall {
			return msg.StopToolUse
		}
	}
	return msg.StopEndTurn
}
func encodeStop(s msg.StopReason, rep *loss.Report) string {
	switch s {
	case msg.StopMaxTokens:
		return "length"
	case msg.StopContentFilter:
		return "content_filter"
	case msg.StopToolUse:
		return "tool_calls"
	case msg.StopError:
		return "error"
	case msg.StopSequence:
		shared.Note(rep, wire, "stop_reason", loss.Degraded, "stop sequence indistinguishable from end turn")
	}
	return "stop"
}
