package gemini

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type declaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	JSONSchema  json.RawMessage `json:"parametersJsonSchema,omitempty"`
}
type tools struct {
	Functions []declaration `json:"functionDeclarations"`
}
type calling struct {
	Mode  string   `json:"mode"`
	Names []string `json:"allowedFunctionNames,omitempty"`
}
type toolConfig struct {
	Calling calling `json:"functionCallingConfig"`
}
type thinking struct {
	Budget  *int   `json:"thinkingBudget,omitempty"`
	Include bool   `json:"includeThoughts,omitempty"`
	Level   string `json:"thinkingLevel,omitempty"`
}
type generation struct {
	Max         int       `json:"maxOutputTokens,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	TopP        *float64  `json:"topP,omitempty"`
	Stop        []string  `json:"stopSequences,omitempty"`
	Thinking    *thinking `json:"thinkingConfig,omitempty"`
}

func (*Codec) DecodeRequest(raw []byte) (req msg.Request, rep loss.Report, err error) {
	o, err := shared.Parse(raw)
	if err != nil {
		return req, rep, err
	}
	var system content
	var contents []content
	var definitions []tools
	var config *toolConfig
	var gen generation
	err = o.Fields(map[string]any{"model": &req.Model, "systemInstruction": &system, "contents": &contents, "tools": &definitions,
		"toolConfig": &config, "generationConfig": &gen})
	if err != nil {
		return req, rep, err
	}
	m, err := decodeContent(system)
	if err != nil {
		return req, rep, err
	}
	req.System = m.Parts
	ids := &callIDs{}
	for _, c := range contents {
		m, e := decodeContent(c)
		if e != nil {
			return req, rep, e
		}
		ids.assign(m.Parts, &rep)
		req.Messages = append(req.Messages, m)
	}
	req.Tools = decodeTools(definitions)
	req.MaxTokens = gen.Max
	req.Temperature = gen.Temperature
	req.TopP = gen.TopP
	req.Stop = gen.Stop
	req.Thinking = decodeThinking(gen.Thinking)
	if config != nil {
		req.ToolChoice = decodeChoice(config.Calling, &rep)
	}
	req.Extra = o.Extras(wire, &rep)
	return req, rep, nil
}

func decodeChoice(c calling, rep *loss.Report) *msg.ToolChoice {
	mode := "auto"
	switch c.Mode {
	case "ANY":
		mode = "any"
	case "NONE":
		mode = "none"
	case "VALIDATED":
		shared.Note(rep, wire, "toolConfig.mode", loss.Degraded, "VALIDATED represented as auto")
	}
	if mode == "any" && len(c.Names) == 1 {
		return &msg.ToolChoice{Mode: "tool", Name: c.Names[0]}
	}
	if len(c.Names) > 0 {
		shared.Note(rep, wire, "toolConfig.allowedFunctionNames", loss.Dropped, "multiple allowed functions cannot be represented")
	}
	return &msg.ToolChoice{Mode: mode}
}

func (*Codec) EncodeRequest(req msg.Request) ([]byte, loss.Report, error) {
	var rep loss.Report
	contents := []any{}
	names := map[string]string{}
	for _, m := range mergeResults(req.Messages) {
		contents = append(contents, encodeContent(resolveNames(m, names, &rep), &rep))
	}
	o := map[string]any{"contents": contents}
	if len(req.System) > 0 {
		o["systemInstruction"] = encodeContent(msg.Message{Parts: req.System}, &rep)
	}
	gen := generation{Max: req.MaxTokens, Temperature: req.Temperature, TopP: req.TopP, Stop: req.Stop}
	if req.Thinking != nil {
		gen.Thinking = encodeThinking(req.Thinking, &rep)
	}
	o["generationConfig"] = gen
	if req.Model != "" {
		shared.Note(&rep, wire, "model", loss.Extra, "model must be selected in the request URL")
	}
	if req.Stream {
		shared.Note(&rep, wire, "stream", loss.Extra, "streamGenerateContent must be selected in the request URL")
	}
	if len(req.Metadata) > 0 {
		shared.Note(&rep, wire, "metadata", loss.Dropped, "wire has no arbitrary request metadata")
	}
	if req.ToolChoice != nil {
		o["toolConfig"] = toolConfig{Calling: encodeChoice(req.ToolChoice)}
	}
	functions := []declaration{}
	for _, t := range req.Tools {
		functions = append(functions, declaration{Name: t.Name, Description: t.Description, JSONSchema: t.InputSchema})
	}
	if len(functions) > 0 {
		o["tools"] = []tools{{Functions: functions}}
	}
	shared.StrictLoss(req.Tools, wire, &rep)
	shared.Merge(o, req.Extra, wire, &rep)
	b, err := json.Marshal(o)
	return b, rep, err
}

// mergeResults joins back-to-back tool-result messages: Gemini takes every response to one call turn in one content.
func mergeResults(msgs []msg.Message) []msg.Message {
	out := make([]msg.Message, 0, len(msgs))
	for _, m := range msgs {
		if n := len(out); n > 0 && out[n-1].Role == m.Role && onlyResults(m) && onlyResults(out[n-1]) {
			out[n-1].Parts = append(slices.Clone(out[n-1].Parts), m.Parts...)
			continue
		}
		out = append(out, m)
	}
	return out
}

// onlyResults reports a message made of tool results alone.
func onlyResults(m msg.Message) bool {
	return len(m.Parts) > 0 && !slices.ContainsFunc(m.Parts, func(p msg.ContentPart) bool { return p.Kind != msg.PartToolResult })
}

func resolveNames(m msg.Message, names map[string]string, rep *loss.Report) msg.Message {
	out := msg.Message{Role: m.Role, Parts: append([]msg.ContentPart(nil), m.Parts...)}
	for i, p := range out.Parts {
		if p.Kind == msg.PartToolCall {
			names[p.ToolCallID] = p.ToolName
		}
		if p.Kind == msg.PartToolResult && p.ToolName == "" {
			out.Parts[i].ToolName = names[p.ToolCallID]
			if out.Parts[i].ToolName == "" {
				shared.Note(rep, wire, "functionResponse.name", loss.Unsupported, "result has no matching named call")
			}
		}
	}
	return out
}
func encodeChoice(c *msg.ToolChoice) calling {
	switch c.Mode {
	case "any":
		return calling{Mode: "ANY"}
	case "none":
		return calling{Mode: "NONE"}
	case "tool":
		return calling{Mode: "ANY", Names: []string{c.Name}}
	}
	return calling{Mode: "AUTO"}
}
func encodeThinking(t *msg.ThinkingConfig, rep *loss.Report) *thinking {
	var level string
	switch t.Effort {
	case route.EffortMinimal:
		level = "LOW"
		shared.Note(rep, wire, "generationConfig.thinkingConfig.thinkingLevel", loss.Degraded, "minimal clamped to LOW")
	case route.EffortLow, route.EffortMedium, route.EffortHigh:
		level = strings.ToUpper(string(t.Effort))
	case route.EffortXHigh:
		level = "HIGH"
		shared.Note(rep, wire, "generationConfig.thinkingConfig.thinkingLevel", loss.Degraded, "xhigh clamped to HIGH")
	default:
		level = strings.ToUpper(string(t.Effort))
	}
	out := &thinking{Include: t.Enabled, Level: level}
	if !t.Enabled || t.BudgetTokens != 0 {
		budget := t.BudgetTokens
		if !t.Enabled {
			budget = 0
		}
		out.Budget = &budget
	}
	return out
}

func decodeThinking(t *thinking) *msg.ThinkingConfig {
	if t == nil {
		return nil
	}
	out := &msg.ThinkingConfig{Enabled: true, Effort: route.Effort(strings.ToLower(t.Level))}
	if t.Budget != nil {
		out.BudgetTokens = *t.Budget
		out.Enabled = *t.Budget != 0
	}
	return out
}

func decodeTools(definitions []tools) []msg.ToolDef {
	out := []msg.ToolDef{}
	for _, set := range definitions {
		for _, t := range set.Functions {
			schema := t.Parameters
			if len(t.JSONSchema) > 0 {
				schema = t.JSONSchema
			}
			out = append(out, msg.ToolDef{Name: t.Name, Description: t.Description, InputSchema: schema})
		}
	}
	return out
}
