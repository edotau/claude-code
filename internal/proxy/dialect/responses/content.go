package responses

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type item struct {
	Type      string          `json:"type"`
	ID        string          `json:"id,omitempty"`
	Role      msg.Role        `json:"role,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	Summary   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"summary,omitempty"`
	Encrypted string `json:"encrypted_content,omitempty"`
}

func decodePart(raw json.RawMessage) (msg.ContentPart, error) {
	var b struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Image   string `json:"image_url"`
		Refusal string `json:"refusal"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return msg.ContentPart{}, err
	}
	p := msg.ContentPart{Raw: shared.Capture(wire, raw, b)}
	switch b.Type {
	case "input_text", "output_text", "text":
		p.Kind = msg.PartText
		p.Text = b.Text
	case "input_image":
		p.Kind = msg.PartImage
		shared.ReadImageURL(&p, b.Image)
	case "refusal":
		p.Kind = msg.PartText
		p.Text = b.Refusal
	default:
		p.Kind = msg.PartRaw
	}
	return p, nil
}

func decodeItem(raw json.RawMessage, rep *loss.Report) (msg.Message, error) {
	var v item
	if err := json.Unmarshal(raw, &v); err != nil {
		return msg.Message{}, err
	}
	m := msg.Message{Role: v.Role}
	p := msg.ContentPart{Raw: shared.Capture(wire, raw, v)}
	switch v.Type {
	case "message", "":
		parts, err := shared.TextParts(v.Content, decodePart)
		m.Parts = parts
		return m, err
	case "function_call":
		m.Role = msg.RoleAssistant
		p.Kind = msg.PartToolCall
		p.ToolCallID = v.CallID
		p.ToolName = v.Name
		p.Arguments = shared.Arguments(v.Arguments)
	case "function_call_output":
		m.Role = msg.RoleTool
		p.Kind = msg.PartToolResult
		p.ToolCallID = v.CallID
		if json.Unmarshal(v.Output, &p.Text) != nil {
			p.Arguments = v.Output
		}
	case "reasoning":
		m.Role = msg.RoleAssistant
		p.Kind = msg.PartThinking
		for _, s := range v.Summary {
			p.Thinking += s.Text
		}
		if v.Encrypted != "" {
			shared.Note(rep, wire, "reasoning.encrypted_content", loss.Extra, "encrypted reasoning retained in raw item")
		}
	default:
		m.Role = msg.RoleAssistant
		p.Kind = msg.PartRaw
	}
	m.Parts = []msg.ContentPart{p}
	return m, nil
}

func encodePart(p msg.ContentPart, role msg.Role, rep *loss.Report) any {
	shared.PartLosses(p, wire, rep)
	o := shared.Base(p, wire)
	switch p.Kind {
	case msg.PartText:
		typ := "input_text"
		if role == msg.RoleAssistant {
			typ = "output_text"
		}
		o["type"] = typ
		o["text"] = p.Text
		if typ == "output_text" {
			o["annotations"] = []any{}
		}
	case msg.PartImage:
		o["type"] = "input_image"
		o["image_url"] = shared.ImageURL(p)
	case msg.PartRaw:
		return shared.RawValue(p.Raw, wire)
	default:
		return nil
	}
	return o
}

func encodeItems(m msg.Message, rep *loss.Report) []any {
	out := []any{}
	content := []any{}
	flush := func() {
		if len(content) > 0 {
			out = append(out, map[string]any{"type": "message", "role": m.Role, "content": content})
			content = []any{}
		}
	}
	for _, p := range m.Parts {
		if p.Kind == msg.PartText || p.Kind == msg.PartImage {
			content = append(content, encodePart(p, m.Role, rep))
			continue
		}
		flush()
		shared.PartLosses(p, wire, rep)
		if v := encodeItem(p, rep); v != nil {
			out = append(out, v)
		}
	}
	flush()
	return out
}

func encodeItem(p msg.ContentPart, rep *loss.Report) any {
	o := shared.Base(p, wire)
	switch p.Kind {
	case msg.PartToolCall:
		o["type"] = "function_call"
		o["call_id"] = p.ToolCallID
		o["name"] = p.ToolName
		o["arguments"] = shared.ArgumentText(p.Arguments)
	case msg.PartToolResult:
		o["type"] = "function_call_output"
		o["call_id"] = p.ToolCallID
		text := shared.ToolError(p, wire, rep)
		if len(p.Arguments) > 0 {
			text += string(p.Arguments)
			shared.Note(rep, wire, "function_call_output", loss.Degraded, "structured result rendered as JSON text")
		}
		o["output"] = text
	case msg.PartThinking:
		o["type"] = "reasoning"
		o["summary"] = []any{map[string]any{"type": "summary_text", "text": p.Thinking}}
		if shared.Foreign(p.Raw, wire) {
			shared.Note(rep, wire, "thinking", loss.Degraded, "reasoning text represented as a summary")
		}
	case msg.PartRaw:
		return shared.RawValue(p.Raw, wire)
	default:
		shared.Note(rep, wire, "content.kind", loss.Dropped, "unrecognized content kind")
		return nil
	}
	return o
}
