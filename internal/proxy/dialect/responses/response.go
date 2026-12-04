package responses

import (
	"encoding/json"
	"fmt"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type usage struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	Total        int64 `json:"total_tokens"`
	InputDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails struct {
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u usage) neutral() meter.Usage {
	return meter.Usage{InputTokens: max(0, u.Input-u.InputDetails.Cached), OutputTokens: u.Output, CacheReadTokens: u.InputDetails.Cached, ReasoningTokens: u.OutputDetails.Reasoning}
}
func usageOf(u meter.Usage, rep *loss.Report) usage {
	v := usage{Input: u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens, Output: u.OutputTokens, Total: u.TotalTokens()}
	v.InputDetails.Cached = u.CacheReadTokens
	v.OutputDetails.Reasoning = u.ReasoningTokens
	if u.CacheWriteTokens > 0 {
		shared.Note(rep, wire, "usage.cache_creation_tokens", loss.Degraded, "cache writes folded into input")
	}
	return v
}

type response struct {
	ID         string            `json:"id"`
	Model      route.ModelID     `json:"model"`
	Status     string            `json:"status"`
	Output     []json.RawMessage `json:"output"`
	Usage      usage             `json:"usage"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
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
	resp = msg.Response{ID: r.ID, Model: r.Model, Usage: r.Usage.neutral(), Raw: shared.Capture(wire, raw, r)}
	for _, v := range r.Output {
		m, e := decodeItem(v, &rep)
		if e != nil {
			return resp, rep, e
		}
		resp.Parts = append(resp.Parts, m.Parts...)
	}
	resp.StopReason = decodeStop(r, resp.Parts)
	shared.Unknown(raw, wire, "response", &rep, "id", "model", "status", "output", "usage", "incomplete_details", "object", "created_at", "error")
	return resp, rep, nil
}

func (*Codec) EncodeResponse(resp msg.Response) ([]byte, loss.Report, error) {
	var rep loss.Report
	shared.RawLosses(resp.Raw, wire, "response", &rep)
	o := responseObject(resp, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

func responseObject(resp msg.Response, rep *loss.Report) map[string]any {
	status, reason := encodeStop(resp.StopReason, rep)
	o := map[string]any{"id": resp.ID, "object": "response", "created_at": 0, "model": resp.Model, "status": status,
		"output": responseItems(resp.Parts, rep), "usage": usageOf(resp.Usage, rep), "error": nil, "incomplete_details": nil}
	if reason != "" {
		o["incomplete_details"] = map[string]any{"reason": reason}
	}
	if resp.StopReason == msg.StopError {
		o["error"] = map[string]any{"code": "server_error", "message": "upstream error"}
	}
	return o
}

func decodeStop(r response, parts []msg.ContentPart) msg.StopReason {
	if r.Status == "failed" || r.Status == "cancelled" {
		return msg.StopError
	}
	if r.Incomplete.Reason == "max_output_tokens" {
		return msg.StopMaxTokens
	}
	if r.Incomplete.Reason == "content_filter" {
		return msg.StopContentFilter
	}
	for _, p := range parts {
		var block struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(shared.Original(p.Raw, wire), &block)
		if block.Type == "refusal" {
			return msg.StopContentFilter
		}
		if p.Kind == msg.PartToolCall {
			return msg.StopToolUse
		}
	}
	return msg.StopEndTurn
}
func encodeStop(s msg.StopReason, rep *loss.Report) (string, string) {
	switch s {
	case msg.StopMaxTokens:
		return "incomplete", "max_output_tokens"
	case msg.StopContentFilter:
		return "incomplete", "content_filter"
	case msg.StopError:
		return "failed", ""
	case msg.StopSequence:
		shared.Note(rep, wire, "stop_reason", loss.Degraded, "stop sequence represented as completed")
	}
	return "completed", ""
}

func responseItems(parts []msg.ContentPart, rep *loss.Report) []any {
	items := encodeItems(msg.Message{Role: msg.RoleAssistant, Parts: parts}, rep)
	for i, value := range items {
		o, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if _, ok := o["id"]; !ok {
			o["id"] = fmt.Sprintf("item_%d", i)
		}
		if o["type"] == "message" || o["type"] == "function_call" {
			o["status"] = "completed"
		}
	}
	return items
}
