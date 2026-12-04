package anthropic

import (
	"encoding/json"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type turn struct {
	Role    msg.Role        `json:"role"`
	Content json.RawMessage `json:"content"`
}
type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"input_schema"`
}
type choice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}
type thinking struct {
	Type   string `json:"type"`
	Budget int    `json:"budget_tokens,omitempty"`
}

func (*Codec) DecodeRequest(raw []byte) (req msg.Request, rep loss.Report, err error) {
	o, err := shared.Parse(raw)
	if err != nil {
		return req, rep, err
	}
	var system json.RawMessage
	var turns []turn
	var tools []tool
	var pick *choice
	var think *thinking
	var output struct {
		Effort route.Effort `json:"effort"`
	}
	err = o.Fields(map[string]any{"model": &req.Model, "system": &system, "messages": &turns, "tools": &tools,
		"tool_choice": &pick, "max_tokens": &req.MaxTokens, "temperature": &req.Temperature, "top_p": &req.TopP,
		"stop_sequences": &req.Stop, "stream": &req.Stream, "thinking": &think, "metadata": &req.Metadata, "output_config": &output})
	if err != nil {
		return req, rep, err
	}
	req.System, err = shared.TextParts(system, decodePart)
	if err != nil {
		return req, rep, err
	}
	for _, t := range turns {
		parts, e := shared.TextParts(t.Content, decodePart)
		if e != nil {
			return req, rep, e
		}
		req.Messages = append(req.Messages, msg.Message{Role: t.Role, Parts: parts})
	}
	for _, t := range tools {
		req.Tools = append(req.Tools, msg.ToolDef{Name: t.Name, Description: t.Description, InputSchema: t.Schema})
	}
	if pick != nil {
		req.ToolChoice = &msg.ToolChoice{Mode: pick.Type, Name: pick.Name}
	}
	req.Thinking = decodeThinking(think, output.Effort)
	req.Extra = o.Extras(wire, &rep)
	return req, rep, nil
}

// defaultMaxTokens fills max_tokens for translated requests that set none; 32k fits every current Claude model.
const defaultMaxTokens = 32000

func (*Codec) EncodeRequest(req msg.Request) ([]byte, loss.Report, error) {
	var rep loss.Report
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens // Messages requires max_tokens; OpenAI-shaped callers may leave it out
	}
	o := map[string]any{"model": req.Model, "messages": encodeTurns(req.Messages, &rep), "max_tokens": maxTokens}
	shared.Put(o, "system", encodeParts(req.System, &rep), len(req.System) > 0)
	shared.Put(o, "temperature", req.Temperature, req.Temperature != nil)
	shared.Put(o, "top_p", req.TopP, req.TopP != nil)
	shared.Put(o, "stop_sequences", req.Stop, len(req.Stop) > 0)
	shared.Put(o, "stream", req.Stream, req.Stream)
	shared.Put(o, "metadata", req.Metadata, len(req.Metadata) > 0)
	if req.ToolChoice != nil {
		o["tool_choice"] = choice{Type: req.ToolChoice.Mode, Name: req.ToolChoice.Name}
	}
	if req.Thinking != nil {
		typ := "disabled"
		if req.Thinking.Enabled {
			typ = "enabled"
		}
		if req.Thinking.Enabled && req.Thinking.BudgetTokens == 0 {
			typ = "adaptive"
		}
		o["thinking"] = thinking{Type: typ, Budget: req.Thinking.BudgetTokens}
		if req.Thinking.Effort != "" {
			o["output_config"] = map[string]any{"effort": req.Thinking.Effort}
		}
	}
	var tools []tool
	for _, t := range req.Tools {
		tools = append(tools, tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	shared.Put(o, "tools", tools, len(tools) > 0)
	shared.StrictLoss(req.Tools, wire, &rep)
	shared.Merge(o, req.Extra, wire, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

func encodeTurns(turns []msg.Message, rep *loss.Report) []any {
	out := make([]any, 0, len(turns))
	for _, t := range turns {
		role := t.Role
		if role == msg.RoleTool {
			role = msg.RoleUser
		}
		if role == msg.RoleSystem {
			role = msg.RoleUser
			shared.Note(rep, wire, "messages.role", loss.Degraded, "system turn encoded as user")
		}
		out = append(out, map[string]any{"role": role, "content": encodeParts(t.Parts, rep)})
	}
	return out
}

func decodeThinking(t *thinking, effort route.Effort) *msg.ThinkingConfig {
	if t == nil && effort == "" {
		return nil
	}
	out := &msg.ThinkingConfig{Enabled: true, Effort: effort}
	if t != nil {
		out.Enabled = t.Type != "disabled"
		out.BudgetTokens = t.Budget
	}
	return out
}
