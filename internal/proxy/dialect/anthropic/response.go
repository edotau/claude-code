package anthropic

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type usage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
	Read   int64 `json:"cache_read_input_tokens,omitempty"`
	Write  int64 `json:"cache_creation_input_tokens,omitempty"`
}

func (u usage) neutral() meter.Usage {
	return meter.Usage{InputTokens: u.Input, OutputTokens: u.Output, CacheReadTokens: u.Read, CacheWriteTokens: u.Write}
}
func usageOf(u meter.Usage) usage {
	return usage{u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens}
}

type response struct {
	ID      string          `json:"id"`
	Model   route.ModelID   `json:"model"`
	Content json.RawMessage `json:"content"`
	Stop    string          `json:"stop_reason"`
	Usage   usage           `json:"usage"`
}

func (*Codec) DecodeResponse(raw []byte) (resp msg.Response, rep loss.Report, err error) {
	var r response
	if _, err = shared.Parse(raw); err != nil {
		return resp, rep, err
	}
	if err = json.Unmarshal(raw, &r); err != nil {
		return resp, rep, err
	}
	resp = msg.Response{ID: r.ID, Model: r.Model, StopReason: decodeStop(r.Stop, &rep), Usage: r.Usage.neutral(), Raw: shared.Capture(wire, raw, r)}
	resp.Parts, err = shared.TextParts(r.Content, decodePart)
	shared.Unknown(raw, wire, "response", &rep, "id", "type", "role", "model", "content", "stop_reason", "usage")
	return resp, rep, err
}

func (*Codec) EncodeResponse(resp msg.Response) ([]byte, loss.Report, error) {
	var rep loss.Report
	shared.RawLosses(resp.Raw, wire, "response", &rep)
	if resp.Usage.ReasoningTokens > 0 {
		shared.Note(&rep, wire, "usage.reasoning_tokens", loss.Dropped, "no separate reasoning count")
	}
	o := map[string]any{"id": resp.ID, "type": "message", "role": "assistant", "model": resp.Model,
		"content": encodeParts(resp.Parts, &rep), "stop_reason": encodeStop(resp.StopReason), "stop_sequence": nil, "usage": usageOf(resp.Usage)}
	b, err := json.Marshal(o)
	return b, rep, err
}

func decodeStop(s string, rep *loss.Report) msg.StopReason {
	switch s {
	case "", "end_turn":
		return msg.StopEndTurn
	case "max_tokens":
		return msg.StopMaxTokens
	case "tool_use":
		return msg.StopToolUse
	case "stop_sequence":
		return msg.StopSequence
	case "refusal":
		return msg.StopContentFilter
	default:
		shared.Note(rep, wire, "stop_reason", loss.Degraded, "unrecognized stop reason")
		return msg.StopError
	}
}
func encodeStop(s msg.StopReason) string {
	if s == msg.StopContentFilter {
		return "refusal"
	}
	if s == "" {
		return "end_turn"
	}
	return string(s)
}
