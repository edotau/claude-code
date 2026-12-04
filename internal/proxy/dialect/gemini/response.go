package gemini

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
	Input    int64 `json:"promptTokenCount"`
	Output   int64 `json:"candidatesTokenCount"`
	Cached   int64 `json:"cachedContentTokenCount,omitempty"`
	Thoughts int64 `json:"thoughtsTokenCount,omitempty"`
	Total    int64 `json:"totalTokenCount"`
}

func (u usage) neutral() meter.Usage {
	return meter.Usage{InputTokens: max(0, u.Input-u.Cached), OutputTokens: u.Output + u.Thoughts, CacheReadTokens: u.Cached, ReasoningTokens: u.Thoughts}
}
func usageOf(u meter.Usage, rep *loss.Report) usage {
	if u.CacheWriteTokens > 0 {
		shared.Note(rep, wire, "usage.cache_creation_tokens", loss.Degraded, "cache writes folded into prompt tokens")
	}
	return usage{Input: u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens, Output: max(0, u.OutputTokens-u.ReasoningTokens), Cached: u.CacheReadTokens, Thoughts: u.ReasoningTokens, Total: u.TotalTokens()}
}

type candidate struct {
	Index   int     `json:"index"`
	Content content `json:"content"`
	Finish  string  `json:"finishReason"`
}
type response struct {
	ID         string        `json:"responseId"`
	Model      route.ModelID `json:"modelVersion"`
	Candidates []candidate   `json:"candidates"`
	Usage      *usage        `json:"usageMetadata"`
	Feedback   struct {
		Block string `json:"blockReason"`
	} `json:"promptFeedback"`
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
	resp = msg.Response{ID: r.ID, Model: r.Model, Raw: shared.Capture(wire, raw, r)}
	if r.Usage != nil {
		resp.Usage = r.Usage.neutral()
	}
	if r.Feedback.Block != "" {
		resp.StopReason = msg.StopContentFilter
		return resp, rep, nil
	}
	if len(r.Candidates) == 0 {
		return resp, rep, errors.New("gemini response has no candidates")
	}
	m, err := decodeContent(r.Candidates[0].Content)
	if err != nil {
		return resp, rep, err
	}
	ids := &callIDs{}
	ids.assign(m.Parts, &rep)
	resp.Parts = m.Parts
	resp.StopReason = decodeStop(r.Candidates[0].Finish, m.Parts)
	if len(r.Candidates) > 1 {
		shared.Note(&rep, wire, "candidates[1:]", loss.Dropped, "neutral response represents one candidate")
	}
	shared.Unknown(raw, wire, "response", &rep, "responseId", "modelVersion", "candidates", "usageMetadata", "promptFeedback")
	return resp, rep, nil
}

func (*Codec) EncodeResponse(resp msg.Response) ([]byte, loss.Report, error) {
	var rep loss.Report
	shared.RawLosses(resp.Raw, wire, "response", &rep)
	o := map[string]any{"responseId": resp.ID, "modelVersion": resp.Model,
		"candidates":    []any{map[string]any{"index": 0, "content": encodeContent(msg.Message{Role: msg.RoleAssistant, Parts: resp.Parts}, &rep), "finishReason": encodeStop(resp.StopReason, &rep)}},
		"usageMetadata": usageOf(resp.Usage, &rep)}
	b, err := json.Marshal(o)
	return b, rep, err
}

func decodeStop(s string, parts []msg.ContentPart) msg.StopReason {
	switch s {
	case "MAX_TOKENS":
		return msg.StopMaxTokens
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII", "IMAGE_SAFETY":
		return msg.StopContentFilter
	case "", "STOP":
		for _, p := range parts {
			if p.Kind == msg.PartToolCall {
				return msg.StopToolUse
			}
		}
		return msg.StopEndTurn
	default:
		return msg.StopError
	}
}
func encodeStop(s msg.StopReason, rep *loss.Report) string {
	switch s {
	case msg.StopMaxTokens:
		return "MAX_TOKENS"
	case msg.StopContentFilter:
		return "SAFETY"
	case msg.StopError:
		return "OTHER"
	case msg.StopSequence:
		shared.Note(rep, wire, "stop_reason", loss.Degraded, "stop sequence indistinguishable from end turn")
	}
	return "STOP"
}
