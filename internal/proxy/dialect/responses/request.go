package responses

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict,omitempty"`
}

func (*Codec) DecodeRequest(raw []byte) (req msg.Request, rep loss.Report, err error) {
	o, err := shared.Parse(raw)
	if err != nil {
		return req, rep, err
	}
	var input json.RawMessage
	var instructions string
	var tools []tool
	var pick json.RawMessage
	var reasoning *struct {
		Effort route.Effort `json:"effort"`
	}
	err = o.Fields(map[string]any{"model": &req.Model, "input": &input, "instructions": &instructions, "tools": &tools,
		"tool_choice": &pick, "max_output_tokens": &req.MaxTokens, "temperature": &req.Temperature, "top_p": &req.TopP,
		"stream": &req.Stream, "reasoning": &reasoning, "metadata": &req.Metadata})
	if err != nil {
		return req, rep, err
	}
	if instructions != "" {
		req.System = []msg.ContentPart{{Kind: msg.PartText, Text: instructions}}
	}
	req.Messages, err = decodeInput(input, &rep)
	if err != nil {
		return req, rep, err
	}
	for _, t := range tools {
		if t.Type != "function" {
			shared.Note(&rep, wire, "tools", loss.Dropped, "hosted tool has no neutral function definition")
			continue
		}
		req.Tools = append(req.Tools, msg.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.Parameters, Strict: t.Strict})
	}
	req.ToolChoice, err = decodeChoice(pick)
	if reasoning != nil {
		req.Thinking = &msg.ThinkingConfig{Enabled: reasoning.Effort != "none", Effort: reasoning.Effort}
	}
	req.Extra = o.Extras(wire, &rep)
	return req, rep, err
}

func decodeInput(raw json.RawMessage, rep *loss.Report) ([]msg.Message, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []msg.Message{{Role: msg.RoleUser, Parts: []msg.ContentPart{{Kind: msg.PartText, Text: text}}}}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := []msg.Message{}
	for _, v := range items {
		m, err := decodeItem(v, rep)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func decodeChoice(raw json.RawMessage) (*msg.ToolChoice, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var mode string
	if json.Unmarshal(raw, &mode) == nil {
		if mode == "required" {
			mode = "any"
		}
		return &msg.ToolChoice{Mode: mode}, nil
	}
	var t tool
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, err
	}
	return &msg.ToolChoice{Mode: "tool", Name: t.Name}, nil
}

func (*Codec) EncodeRequest(req msg.Request) ([]byte, loss.Report, error) {
	var rep loss.Report
	input := []any{}
	for _, m := range req.Messages {
		input = append(input, encodeItems(m, &rep)...)
	}
	o := map[string]any{"model": req.Model, "input": input}
	shared.Put(o, "instructions", shared.Text(req.System, wire, "system", &rep), len(req.System) > 0)
	shared.Put(o, "max_output_tokens", req.MaxTokens, req.MaxTokens > 0)
	shared.Put(o, "temperature", req.Temperature, req.Temperature != nil)
	shared.Put(o, "top_p", req.TopP, req.TopP != nil)
	shared.Put(o, "stream", req.Stream, req.Stream)
	shared.Put(o, "metadata", req.Metadata, len(req.Metadata) > 0)
	if len(req.Stop) > 0 {
		shared.Note(&rep, wire, "stop", loss.Dropped, "Responses does not support stop sequences")
	}
	if req.ToolChoice != nil {
		o["tool_choice"] = encodeChoice(req.ToolChoice)
	}
	if req.Thinking != nil {
		encodeThinking(o, req.Thinking, &rep)
	}
	tools := []tool{}
	for _, t := range req.Tools {
		tools = append(tools, tool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.InputSchema, Strict: t.Strict})
	}
	shared.Put(o, "tools", tools, len(tools) > 0)
	shared.Merge(o, req.Extra, wire, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

func encodeChoice(c *msg.ToolChoice) any {
	if c.Mode == "tool" {
		return map[string]any{"type": "function", "name": c.Name}
	}
	if c.Mode == "any" {
		return "required"
	}
	return c.Mode
}
func encodeThinking(o map[string]any, t *msg.ThinkingConfig, rep *loss.Report) {
	effort := t.Effort
	if !t.Enabled {
		effort = "none"
	}
	if effort != "" {
		o["reasoning"] = map[string]any{"effort": effort}
	}
	if t.BudgetTokens > 0 {
		shared.Note(rep, wire, "thinking.budget_tokens", loss.Dropped, "wire only supports effort")
	}
	if t.Enabled && effort == "" {
		shared.Note(rep, wire, "thinking.enabled", loss.Degraded, "model default effort used")
	}
}
