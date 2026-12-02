package translate

import (
	"bytes"
	"encoding/json"
	"strings"
)

const AdvisorName = "advisor"

// AdvisorDescription tells an executor how to invoke the client tool that replaces the advisor server tool.
const AdvisorDescription = "Call with no input to get strategic advice from a stronger reviewer that sees the " +
	"whole conversation; use it before substantive work and before declaring the task done."

func isAdvisor(t inTool) bool {
	return t.Name == AdvisorName && strings.HasPrefix(t.Type, "advisor_")
}

// advisorFunction is the function tool a chat upstream sees in place of the advisor server tool.
func advisorFunction() chatTool {
	return chatTool{Type: "function", Function: toolDef{
		Name:        AdvisorName,
		Description: AdvisorDescription,
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}}
}

// Error codes of an advisor_tool_result_error block.
const (
	AdvisorUnavailable = "unavailable"
	AdvisorMaxUses     = "max_uses_exceeded"
)

// Advisor is a request's advisor server tool (type advisor_20260301): the limits it asks for.
type Advisor struct {
	Model              string
	MaxUses, MaxTokens int
}

// AdvisorOf returns the advisor server tool in an Anthropic request body, or nil.
func AdvisorOf(body []byte) *Advisor {
	// cheap prefilter: skips a full-body JSON scan per attempt; a \u escape can spell the name, so it must decode
	if !bytes.Contains(body, []byte(AdvisorName)) && !bytes.Contains(body, []byte(`\u`)) {
		return nil
	}
	var in struct {
		Tools []inTool `json:"tools"`
	}
	if json.Unmarshal(body, &in) != nil {
		return nil
	}
	for _, t := range in.Tools {
		if t.Name == AdvisorName && strings.HasPrefix(t.Type, "advisor_") {
			return &Advisor{Model: t.Model, MaxUses: t.MaxUses, MaxTokens: t.MaxTokens}
		}
	}
	return nil
}

// AddAdvice appends the server_tool_use block and its result; an errCode makes an error block, uncounted in Advices.
func (a *Answer) AddAdvice(text, stop, errCode string) {
	id := newID("srvtoolu_")
	if errCode == "" {
		a.Advices++
	}
	if stop == "" {
		stop = "end_turn"
	}
	content := map[string]any{"type": "advisor_result", "text": text, "stop_reason": stop}
	if errCode != "" {
		content = map[string]any{"type": "advisor_tool_result_error", "error_code": errCode}
	}
	a.Content = append(a.Content,
		map[string]any{"type": "server_tool_use", "id": id, "name": AdvisorName, "input": map[string]any{}},
		map[string]any{"type": "advisor_tool_result", "tool_use_id": id, "content": content})
}
