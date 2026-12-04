package anthropic

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Cache     json.RawMessage `json:"cache_control"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

func decodePart(raw json.RawMessage) (msg.ContentPart, error) {
	var b block
	if err := json.Unmarshal(raw, &b); err != nil {
		return msg.ContentPart{}, err
	}
	p := msg.ContentPart{Raw: shared.Capture(wire, raw, b), CacheControl: string(b.Cache)}
	switch b.Type {
	case "text":
		p.Kind = msg.PartText
		p.Text = b.Text
	case "thinking":
		p.Kind = msg.PartThinking
		p.Thinking = b.Thinking
		p.Signature = b.Signature
	case "image":
		p.Kind = msg.PartImage
		p.MediaType = b.Source.MediaType
		p.Data = b.Source.Data
		p.URL = b.Source.URL
	case "tool_use":
		p.Kind = msg.PartToolCall
		p.ToolCallID = b.ID
		p.ToolName = b.Name
		p.Arguments = b.Input
	case "tool_result":
		p.Kind = msg.PartToolResult
		p.ToolCallID = b.ToolUseID
		p.IsError = b.IsError
		if json.Unmarshal(b.Content, &p.Text) != nil {
			p.Arguments = b.Content
		}
	default:
		p.Kind = msg.PartRaw
	}
	return p, nil
}

func encodePart(p msg.ContentPart, rep *loss.Report) any {
	shared.PartLosses(p, wire, rep)
	o := shared.Base(p, wire)
	switch p.Kind {
	case msg.PartText:
		o["type"] = "text"
		o["text"] = p.Text
	case msg.PartThinking:
		if !encodeThinkingPart(o, p, rep) {
			return nil
		}
	case msg.PartImage:
		o["type"] = "image"
		o["source"] = imageSource(p)
	case msg.PartToolCall:
		o["type"] = "tool_use"
		o["id"] = p.ToolCallID
		o["name"] = p.ToolName
		o["input"] = shared.ObjectArgs(p.Arguments, wire, rep)
	case msg.PartToolResult:
		encodeResult(o, p, rep)
	case msg.PartRaw:
		return shared.RawValue(p.Raw, wire)
	default:
		shared.Note(rep, wire, "content.kind", loss.Dropped, "unknown neutral content kind")
		return nil
	}
	if p.CacheControl != "" {
		o["cache_control"] = cacheValue(p.CacheControl)
	}
	return o
}

func imageSource(p msg.ContentPart) any {
	if p.URL != "" {
		return map[string]any{"type": "url", "url": p.URL}
	}
	return map[string]any{"type": "base64", "media_type": p.MediaType, "data": p.Data}
}

func cacheValue(value string) any {
	if json.Valid([]byte(value)) {
		return json.RawMessage(value)
	}
	return map[string]string{"type": value}
}

func encodeParts(parts []msg.ContentPart, rep *loss.Report) []any {
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		if v := encodePart(p, rep); v != nil {
			out = append(out, v)
		}
	}
	return out
}

func encodeThinkingPart(o map[string]any, p msg.ContentPart, rep *loss.Report) bool {
	if shared.Foreign(p.Raw, wire) || p.Signature == "" {
		shared.Note(rep, wire, "thinking", loss.Dropped, "Anthropic replay requires an Anthropic signature")
		return false
	}
	o["type"] = "thinking"
	o["thinking"] = p.Thinking
	o["signature"] = p.Signature
	return true
}

func encodeResult(o map[string]any, p msg.ContentPart, rep *loss.Report) {
	o["type"] = "tool_result"
	o["tool_use_id"] = p.ToolCallID
	o["is_error"] = p.IsError
	o["content"] = p.Text
	if len(p.Arguments) == 0 {
		return
	}
	if !shared.Foreign(p.Raw, wire) {
		o["content"] = p.Arguments
	} else {
		o["content"] = string(p.Arguments)
		shared.Note(rep, wire, "tool_result.content", loss.Degraded, "foreign structured result rendered as JSON text")
	}
}
