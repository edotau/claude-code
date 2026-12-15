package gemini

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type content struct {
	Role  string            `json:"role,omitempty"`
	Parts []json.RawMessage `json:"parts"`
}
type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}
type functionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}
type part struct {
	Text      *string `json:"text"`
	Thought   bool    `json:"thought"`
	Signature string  `json:"thoughtSignature"`
	Inline    *struct {
		MIME string `json:"mimeType"`
		Data string `json:"data"`
	} `json:"inlineData"`
	File *struct {
		MIME string `json:"mimeType"`
		URI  string `json:"fileUri"`
	} `json:"fileData"`
	Call   *functionCall     `json:"functionCall"`
	Result *functionResponse `json:"functionResponse"`
}

func decodePart(raw json.RawMessage) (msg.ContentPart, error) {
	var b part
	if err := json.Unmarshal(raw, &b); err != nil {
		return msg.ContentPart{}, err
	}
	p := msg.ContentPart{Signature: b.Signature, Raw: shared.Capture(wire, raw, b)}
	switch {
	case b.Call != nil:
		p.Kind = msg.PartToolCall
		p.ToolCallID = b.Call.ID
		p.ToolName = b.Call.Name
		p.Arguments = b.Call.Args
	case b.Result != nil:
		p.Kind = msg.PartToolResult
		p.ToolCallID = b.Result.ID
		p.ToolName = b.Result.Name
		p.Arguments = b.Result.Response
		var result map[string]json.RawMessage
		if json.Unmarshal(b.Result.Response, &result) == nil {
			_, p.IsError = result["error"]
		}
	case b.Thought:
		p.Kind = msg.PartThinking
		if b.Text != nil {
			p.Thinking = *b.Text
		}
	case b.Text != nil:
		p.Kind = msg.PartText
		p.Text = *b.Text
	case b.Inline != nil:
		p.Kind = msg.PartImage
		p.MediaType = b.Inline.MIME
		p.Data = b.Inline.Data
	case b.File != nil:
		p.Kind = msg.PartImage
		p.MediaType = b.File.MIME
		p.URL = b.File.URI
	default:
		p.Kind = msg.PartRaw
	}
	return p, nil
}

func decodeContent(c content) (msg.Message, error) {
	role := msg.RoleUser
	if c.Role == "model" {
		role = msg.RoleAssistant
	}
	m := msg.Message{Role: role}
	for _, raw := range c.Parts {
		p, err := decodePart(raw)
		if err != nil {
			return m, err
		}
		m.Parts = append(m.Parts, p)
	}
	return m, nil
}

func encodePart(p msg.ContentPart, rep *loss.Report) any {
	shared.PartLosses(p, wire, rep)
	o := shared.Base(p, wire)
	switch p.Kind {
	case msg.PartText:
		o["text"] = p.Text
	case msg.PartThinking:
		o["text"] = p.Thinking
		o["thought"] = true
	case msg.PartImage:
		if p.URL != "" {
			o["fileData"] = map[string]any{"mimeType": p.MediaType, "fileUri": p.URL}
		} else {
			o["inlineData"] = map[string]any{"mimeType": p.MediaType, "data": p.Data}
		}
	case msg.PartToolCall:
		o["functionCall"] = functionCall{ID: p.ToolCallID, Name: p.ToolName, Args: shared.ObjectArgs(p.Arguments, wire, rep)}
	case msg.PartToolResult:
		o["functionResponse"] = functionResponse{ID: p.ToolCallID, Name: p.ToolName, Response: resultValue(p, rep)}
	case msg.PartRaw:
		return shared.RawValue(p.Raw, wire)
	default:
		shared.Note(rep, wire, "content.kind", loss.Dropped, "unrecognized content kind")
		return nil
	}
	if sig := shared.Signature(p, wire); sig != "" {
		o["thoughtSignature"] = sig
	} else if p.Kind == msg.PartToolCall {
		o["thoughtSignature"] = "skip_thought_signature_validator"
	}
	return o
}

func resultValue(p msg.ContentPart, rep *loss.Report) json.RawMessage {
	if len(p.Arguments) > 0 && !shared.Foreign(p.Raw, wire) {
		return shared.ObjectArgs(p.Arguments, wire, rep)
	}
	key := "result"
	if p.IsError {
		key = "error"
	}
	var value any = p.Text
	if len(p.Arguments) > 0 {
		value = p.Arguments
	}
	b, _ := json.Marshal(map[string]any{key: value})
	return b
}

func encodeContent(m msg.Message, rep *loss.Report) any {
	role := "user"
	if m.Role == msg.RoleAssistant {
		role = "model"
	}
	parts := []any{}
	for _, p := range m.Parts {
		if v := encodePart(p, rep); v != nil {
			parts = append(parts, v)
		}
	}
	return map[string]any{"role": role, "parts": parts}
}
