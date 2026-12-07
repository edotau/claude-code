package openai

import (
	"encoding/json"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
	Arguments   string          `json:"arguments,omitempty"`
}
type call struct {
	Index    int      `json:"index,omitempty"`
	ID       string   `json:"id,omitempty"`
	Type     string   `json:"type,omitempty"`
	Function function `json:"function"`
}
type turn struct {
	Role      msg.Role        `json:"role"`
	Content   json.RawMessage `json:"content"`
	Reasoning string          `json:"reasoning_content,omitempty"`
	Refusal   string          `json:"refusal,omitempty"`
	Calls     []call          `json:"tool_calls,omitempty"`
	CallID    string          `json:"tool_call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
}

func decodePart(raw json.RawMessage) (msg.ContentPart, error) {
	var b struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Image struct {
			URL string `json:"url"`
		} `json:"image_url"`
		Summary []struct {
			Text string `json:"text"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return msg.ContentPart{}, err
	}
	p := msg.ContentPart{Raw: shared.Capture(wire, raw, b)}
	switch b.Type {
	case "text":
		p.Kind = msg.PartText
		p.Text = b.Text
	case "image_url":
		p.Kind = msg.PartImage
		shared.ReadImageURL(&p, b.Image.URL)
	case "reasoning":
		// Some chat endpoints answer with typed parts: reasoning carries its text in summary entries.
		p.Kind = msg.PartThinking
		p.Thinking = b.Text
		for _, s := range b.Summary {
			p.Thinking += s.Text
		}
	default:
		p.Kind = msg.PartRaw
	}
	return p, nil
}

func decodeTurn(t turn, rep *loss.Report) (msg.Message, error) {
	parts, err := shared.TextParts(t.Content, decodePart)
	if err != nil {
		return msg.Message{}, err
	}
	if t.Role == msg.RoleTool {
		raw := t.Content
		var text string
		if json.Unmarshal(raw, &text) != nil {
			text = string(raw)
		}
		parts = []msg.ContentPart{{Kind: msg.PartToolResult, ToolCallID: t.CallID, ToolName: t.Name, Text: text}}
	}
	if t.Reasoning != "" {
		parts = append(parts, msg.ContentPart{Kind: msg.PartThinking, Thinking: t.Reasoning, Raw: shared.Tagged(wire, json.RawMessage(`{}`))})
	}
	if t.Refusal != "" {
		parts = append(parts, msg.ContentPart{Kind: msg.PartText, Text: t.Refusal})
		shared.Note(rep, wire, "refusal", loss.Degraded, "refusal text represented as text")
	}
	for _, c := range t.Calls {
		parts = append(parts, msg.ContentPart{Kind: msg.PartToolCall, ToolCallID: c.ID, ToolName: c.Function.Name, Arguments: shared.Arguments(c.Function.Arguments)})
	}
	return msg.Message{Role: t.Role, Parts: parts}, nil
}

func encodePart(p msg.ContentPart, rep *loss.Report) any {
	shared.PartLosses(p, wire, rep)
	o := shared.Base(p, wire)
	switch p.Kind {
	case msg.PartText:
		o["type"] = "text"
		o["text"] = p.Text
	case msg.PartImage:
		o["type"] = "image_url"
		o["image_url"] = map[string]any{"url": shared.ImageURL(p)}
	case msg.PartRaw:
		return shared.RawValue(p.Raw, wire)
	default:
		return nil
	}
	return o
}

func encodeTurn(t msg.Message, rep *loss.Report) []any {
	o := map[string]any{"role": t.Role}
	content := []any{}
	calls := []call{}
	var reasoning strings.Builder
	results := []any{}
	for _, p := range t.Parts {
		switch p.Kind {
		case msg.PartToolCall:
			shared.PartLosses(p, wire, rep)
			calls = append(calls, call{ID: p.ToolCallID, Type: "function", Function: function{Name: p.ToolName, Arguments: shared.ArgumentText(p.Arguments)}})
		case msg.PartToolResult:
			results = append(results, encodeResult(p, rep))
		case msg.PartThinking:
			shared.PartLosses(p, wire, rep)
			reasoning.WriteString(p.Thinking)
		default:
			if v := encodePart(p, rep); v != nil {
				content = append(content, v)
			}
		}
	}
	shared.Put(o, "reasoning_content", reasoning.String(), reasoning.Len() > 0)
	shared.Put(o, "tool_calls", calls, len(calls) > 0)
	o["content"] = compactContent(content)
	if len(content) == 0 && len(calls) == 0 && reasoning.Len() == 0 && len(results) > 0 {
		return results
	}
	return append([]any{o}, results...)
}

func encodeResult(p msg.ContentPart, rep *loss.Report) any {
	shared.PartLosses(p, wire, rep)
	text := shared.ToolError(p, wire, rep)
	if len(p.Arguments) > 0 {
		text += string(p.Arguments)
		shared.Note(rep, wire, "tool_result.content", loss.Degraded, "structured result rendered as JSON text")
	}
	return map[string]any{"role": "tool", "tool_call_id": p.ToolCallID, "content": text}
}

func compactContent(content []any) any {
	if len(content) == 0 {
		return nil
	}
	if len(content) != 1 {
		return content
	}
	v, ok := content[0].(map[string]any)
	if ok && v["type"] == "text" && len(v) == 2 {
		return v["text"]
	}
	return content
}
