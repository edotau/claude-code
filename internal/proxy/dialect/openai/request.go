package openai

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type tool struct {
	Type     string   `json:"type"`
	Function function `json:"function"`
}

func (*Codec) DecodeRequest(raw []byte) (req msg.Request, rep loss.Report, err error) {
	o, err := shared.Parse(raw)
	if err != nil {
		return req, rep, err
	}
	var turns []turn
	var tools []tool
	var pick, stop json.RawMessage
	var effort route.Effort
	var legacy int
	err = o.Fields(map[string]any{"model": &req.Model, "messages": &turns, "tools": &tools, "tool_choice": &pick,
		"max_completion_tokens": &req.MaxTokens, "max_tokens": &legacy, "temperature": &req.Temperature, "top_p": &req.TopP,
		"stop": &stop, "stream": &req.Stream, "reasoning_effort": &effort, "metadata": &req.Metadata})
	if err != nil {
		return req, rep, err
	}
	if req.MaxTokens == 0 {
		req.MaxTokens = legacy
	}
	req.Stop, err = decodeStops(stop)
	if err != nil {
		return req, rep, err
	}
	for _, t := range turns {
		m, e := decodeTurn(t, &rep)
		if e != nil {
			return req, rep, e
		}
		if t.Role == msg.RoleSystem || t.Role == "developer" {
			req.System = append(req.System, m.Parts...)
		} else {
			req.Messages = append(req.Messages, m)
		}
	}
	req.Tools = decodeTools(tools, &rep)
	req.ToolChoice, err = decodeChoice(pick)
	switch {
	case effort == "none" || effort.Valid():
		req.Thinking = &msg.ThinkingConfig{Enabled: effort != "none", Effort: effort}
	case effort != "":
		shared.Note(&rep, wire, "reasoning_effort", loss.Dropped, "unknown effort "+string(effort))
	}
	req.Extra = o.Extras(wire, &rep)
	return req, rep, err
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
	return &msg.ToolChoice{Mode: "tool", Name: t.Function.Name}, nil
}
func encodeChoice(c *msg.ToolChoice) any {
	if c.Mode == "tool" {
		return tool{Type: "function", Function: function{Name: c.Name}}
	}
	if c.Mode == "any" {
		return "required"
	}
	return c.Mode
}

func (*Codec) EncodeRequest(req msg.Request) ([]byte, loss.Report, error) {
	var rep loss.Report
	turns := []any{}
	if len(req.System) > 0 {
		turns = append(turns, encodeTurn(msg.Message{Role: msg.RoleSystem, Parts: req.System}, &rep)...)
	}
	for _, m := range req.Messages {
		turns = append(turns, encodeTurn(m, &rep)...)
	}
	o := map[string]any{"model": req.Model, "messages": turns}
	shared.Put(o, "max_completion_tokens", req.MaxTokens, req.MaxTokens > 0)
	shared.Put(o, "temperature", req.Temperature, req.Temperature != nil)
	shared.Put(o, "top_p", req.TopP, req.TopP != nil)
	shared.Put(o, "stop", req.Stop, len(req.Stop) > 0)
	shared.Put(o, "stream", req.Stream, req.Stream)
	if req.Stream {
		o["stream_options"] = map[string]bool{"include_usage": true}
	}
	shared.Put(o, "metadata", req.Metadata, len(req.Metadata) > 0)
	if req.ToolChoice != nil {
		o["tool_choice"] = encodeChoice(req.ToolChoice)
	}
	if req.Thinking != nil {
		encodeThinking(o, req.Thinking, &rep)
	}
	tools := []tool{}
	for _, t := range req.Tools {
		tools = append(tools, tool{Type: "function", Function: function{Name: t.Name, Description: t.Description, Parameters: t.InputSchema, Strict: t.Strict}})
	}
	shared.Put(o, "tools", tools, len(tools) > 0)
	shared.Merge(o, req.Extra, wire, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

func encodeThinking(o map[string]any, t *msg.ThinkingConfig, rep *loss.Report) {
	effort := t.Effort
	if !t.Enabled {
		effort = "none"
	}
	if effort != "" {
		o["reasoning_effort"] = effort
	}
	if t.BudgetTokens > 0 {
		shared.Note(rep, wire, "thinking.budget_tokens", loss.Dropped, "wire only supports reasoning effort")
	}
	if t.Enabled && effort == "" {
		shared.Note(rep, wire, "thinking.enabled", loss.Degraded, "model default effort used")
	}
}

func decodeStops(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, nil
	}
	var stops []string
	err := json.Unmarshal(raw, &stops)
	return stops, err
}

func decodeTools(tools []tool, rep *loss.Report) []msg.ToolDef {
	out := []msg.ToolDef{}
	for _, t := range tools {
		if t.Type != "function" {
			shared.Note(rep, wire, "tools", loss.Dropped, "non-function tool")
			continue
		}
		out = append(out, msg.ToolDef{Name: t.Function.Name, Description: t.Function.Description, InputSchema: t.Function.Parameters, Strict: t.Function.Strict})
	}
	return out
}
