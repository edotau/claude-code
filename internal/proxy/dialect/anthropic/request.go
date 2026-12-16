package anthropic

import (
	"encoding/json"
	"slices"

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
	Cache       any             `json:"cache_control,omitempty"`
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

// EncodeRequest writes a Messages body, filling max_tokens when the caller left it out.
func (*Codec) EncodeRequest(req msg.Request) ([]byte, loss.Report, error) {
	var rep loss.Report
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	req, markTools := withBreakpoints(req)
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
			o["output_config"] = map[string]any{"effort": encodeEffort(req.Thinking.Effort, &rep)}
		}
	}
	var tools []tool
	for _, t := range req.Tools {
		tools = append(tools, tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
	}
	if markTools && len(tools) > 0 {
		tools[len(tools)-1].Cache = cacheValue(ephemeral)
	}
	shared.Put(o, "tools", tools, len(tools) > 0)
	shared.StrictLoss(req.Tools, wire, &rep)
	shared.Merge(o, req.Extra, wire, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

// ephemeral is the breakpoint type; other wires name none, so a translated request was billed uncached every turn.
const ephemeral = "ephemeral"

// withBreakpoints marks the system end, turn 0 (on 3+ turns), and the last turn unless the caller set caching.
func withBreakpoints(req msg.Request) (msg.Request, bool) {
	if _, ok := req.Extra["anthropic.cache_control"]; ok {
		return req, false
	}
	named := func(p msg.ContentPart) bool { return p.CacheControl != "" }
	if slices.ContainsFunc(req.System, named) {
		return req, false
	}
	for _, t := range req.Messages {
		if slices.ContainsFunc(t.Parts, named) {
			return req, false
		}
	}
	var system bool
	req.System, system = markLast(req.System)
	if n := len(req.Messages); n > 0 {
		req.Messages = slices.Clone(req.Messages)
		if n >= 3 {
			req.Messages[0].Parts, _ = markLast(req.Messages[0].Parts)
		}
		req.Messages[n-1].Parts, _ = markLast(req.Messages[n-1].Parts)
	}
	return req, !system
}

// markLast returns a copy with the last part that may carry a breakpoint marked; thinking and empty text may not.
func markLast(parts []msg.ContentPart) ([]msg.ContentPart, bool) {
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		if p.Kind == msg.PartThinking || p.Kind == msg.PartRaw || (p.Kind == msg.PartText && p.Text == "") {
			continue
		}
		out := slices.Clone(parts)
		out[i].CacheControl = ephemeral
		return out, true
	}
	return parts, false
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

func encodeEffort(effort route.Effort, rep *loss.Report) string {
	switch effort {
	case route.EffortMinimal:
		shared.Note(rep, wire, "output_config.effort", loss.Degraded, "minimal clamped to low")
		return "low"
	case route.EffortXHigh:
		shared.Note(rep, wire, "output_config.effort", loss.Degraded, "xhigh clamped to max")
		return "max"
	default:
		return string(effort)
	}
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
