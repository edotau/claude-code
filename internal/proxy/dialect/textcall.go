package dialect

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

// textCall watches one reply for a tool call the model wrote as text or reasoning instead of making it.
type textCall struct {
	tools         []msg.ToolDef
	reply         string
	text, thought strings.Builder
	called        bool
	next          int
}

// pass returns ev, with the written call made into a real one just before the reply ends.
func (c *textCall) pass(ev msg.StreamEvent) []msg.StreamEvent {
	if len(c.tools) == 0 {
		return []msg.StreamEvent{ev}
	}
	c.next, c.reply = max(c.next, ev.Index+1), cmp.Or(c.reply, ev.ID)
	switch ev.Kind {
	case msg.EventTextDelta:
		c.text.WriteString(ev.Text)
	case msg.EventThinkingDelta:
		c.thought.WriteString(ev.Thinking)
	case msg.EventToolCallStart:
		c.called = true
	case msg.EventMessageDelta:
		if c.called || ev.StopReason != msg.StopEndTurn {
			break
		}
		name, args, ok := writtenCall(c.text.String(), c.thought.String(), c.tools)
		if !ok {
			break
		}
		c.called, ev.StopReason = true, msg.StopToolUse
		return []msg.StreamEvent{
			{Kind: msg.EventToolCallStart, Index: c.next, ToolCallID: callID(c.reply, args), ToolName: name, ArgsDelta: string(args)},
			{Kind: msg.EventContentStop, Index: c.next}, ev,
		}
	}
	return []msg.StreamEvent{ev}
}

// withWrittenCall does for a whole reply what pass does for a stream.
func withWrittenCall(resp msg.Response, tools []msg.ToolDef) msg.Response {
	if len(tools) == 0 || resp.StopReason != msg.StopEndTurn {
		return resp
	}
	var text, thought strings.Builder
	for _, p := range resp.Parts {
		if p.Kind == msg.PartToolCall {
			return resp
		}
		text.WriteString(p.Text)
		thought.WriteString(p.Thinking)
	}
	name, args, ok := writtenCall(text.String(), thought.String(), tools)
	if !ok {
		return resp
	}
	call := msg.ContentPart{Kind: msg.PartToolCall, ToolCallID: callID(resp.ID, args), ToolName: name, Arguments: args}
	resp.Parts, resp.StopReason = append(slices.Clone(resp.Parts), call), msg.StopToolUse
	return resp
}

// callID differs per reply, so the same call made twice in a session keeps two ids.
func callID(reply string, args json.RawMessage) string {
	return "call_" + textx.ShortHash(append([]byte(reply), args...), 24)
}

// writtenCall reads the call at the end of the text, or of the reasoning when the reply has no text.
func writtenCall(text, thought string, tools []msg.ToolDef) (string, json.RawMessage, bool) {
	said := strings.TrimSpace(text)
	if said == "" {
		said = strings.TrimSpace(thought)
	}
	for _, t := range tools {
		if strings.HasSuffix(strings.TrimSuffix(said, "]"), ")") {
			if raw := textx.DecodeCall(said, t.Name); raw != nil && fits(t, raw) {
				return t.Name, raw, true
			}
		}
	}
	body := strings.TrimSpace(strings.TrimSuffix(said, "```"))
	raw, err := textx.DecodeJSONObject(strings.TrimSuffix(body, "]"))
	if err != nil {
		return "", nil, false
	}
	if name, args, ok := namedCall(said, raw, tools); ok {
		return name, args, true
	}
	name, ok := onlyFit(raw, tools)
	return name, raw, ok
}

// onlyFit names the one tool raw can be meant for: the only fit, or the only one whose every property raw fills.
func onlyFit(raw json.RawMessage, tools []msg.ToolDef) (string, bool) {
	var match, full []string
	for _, t := range tools {
		schema, _ := readSchema(t)
		if len(schema.Required) == 0 || !fits(t, raw) {
			continue
		}
		match = append(match, t.Name)
		var args map[string]json.RawMessage
		if json.Unmarshal(raw, &args) == nil && len(args) == len(schema.Properties) {
			full = append(full, t.Name)
		}
	}
	if len(match) == 1 {
		return match[0], true
	}
	if len(full) == 1 {
		return full[0], true
	}
	return "", false
}

// namedCall reads a call that names its tool: <function=read>{...}, {"name": ..., "arguments": ...}, {"type": "read"}.
func namedCall(said string, raw json.RawMessage, tools []msg.ToolDef) (string, json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return "", nil, false
	}
	for _, t := range tools {
		if strings.Contains(said, "<function="+t.Name+">") && fits(t, raw) {
			return t.Name, raw, true
		}
		for _, key := range []string{"name", "type"} {
			var name string
			if json.Unmarshal(obj[key], &name) != nil || name != t.Name {
				continue
			}
			args := callArgs(obj, key)
			if fits(t, args) {
				return t.Name, args, true
			}
		}
	}
	return "", nil, false
}

func callArgs(obj map[string]json.RawMessage, nameKey string) json.RawMessage {
	for _, key := range []string{"arguments", "parameters", "input"} {
		if args, ok := obj[key]; ok {
			return args
		}
	}
	rest := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		if k != nameKey {
			rest[k] = v
		}
	}
	raw, err := json.Marshal(rest)
	if err != nil {
		return nil
	}
	return raw
}

type toolSchema struct {
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
}

func readSchema(t msg.ToolDef) (toolSchema, error) {
	var s toolSchema
	err := json.Unmarshal(t.InputSchema, &s)
	return s, err
}

// fits reports an object that has every required key of the tool's schema and no key the schema lacks.
func fits(t msg.ToolDef, raw json.RawMessage) bool {
	schema, err := readSchema(t)
	var args map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &args) != nil || len(args) == 0 {
		return false
	}
	for key := range args {
		if _, ok := schema.Properties[key]; !ok {
			return false
		}
	}
	return !slices.ContainsFunc(schema.Required, func(key string) bool { _, ok := args[key]; return !ok })
}
