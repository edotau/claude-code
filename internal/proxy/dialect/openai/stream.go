package openai

import (
	"encoding/json"
	"io"
	"sort"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type toolState struct {
	id      string
	name    string
	started bool
}
type streamReader struct {
	rep     *loss.Report
	started bool
	blocks  map[int]bool
	tools   map[int]*toolState
}

func (*Codec) NewStreamDecoder(r io.Reader) shared.StreamDecoder {
	s := &streamReader{rep: &loss.Report{}, blocks: map[int]bool{}, tools: map[int]*toolState{}}
	return &shared.Decoder{Reader: shared.NewReader(r), Decode: s.decode, Report: s.rep}
}

func (s *streamReader) decode(f shared.Frame) ([]msg.StreamEvent, error) {
	if string(f.Data) == "[DONE]" {
		return append(s.closeBlocks(), msg.StreamEvent{Kind: msg.EventMessageStop}), nil
	}
	var r response
	if err := json.Unmarshal(f.Data, &r); err != nil {
		return nil, err
	}
	if len(r.Error) > 0 {
		return []msg.StreamEvent{{Kind: msg.EventError, Error: string(r.Error)}}, nil
	}
	events := []msg.StreamEvent{}
	if !s.started {
		s.started = true
		events = append(events, msg.StreamEvent{Kind: msg.EventMessageStart, ID: r.ID, Model: r.Model})
	}
	if r.Usage != nil {
		u := r.Usage.neutral()
		events = append(events, msg.StreamEvent{Kind: msg.EventUsage, Usage: &u})
	}
	for _, c := range r.Choices {
		if c.Index != 0 {
			shared.Note(s.rep, wire, "stream.choices", loss.Dropped, "only candidate zero is represented")
			continue
		}
		events = append(events, s.delta(c.Delta)...)
		if c.Finish != "" {
			events = append(events, s.closeBlocks()...)
			events = append(events, msg.StreamEvent{Kind: msg.EventMessageDelta, StopReason: s.finishReason(c.Finish)})
		}
	}
	return events, nil
}

func (s *streamReader) delta(t turn) []msg.StreamEvent {
	out := []msg.StreamEvent{}
	if t.Content != nil && string(t.Content) != "null" {
		var text string
		if json.Unmarshal(t.Content, &text) == nil {
			s.blocks[0] = true
			out = append(out, msg.StreamEvent{Kind: msg.EventTextDelta, Index: 0, Text: text})
		} else {
			out = append(out, s.parts(t.Content)...)
		}
	}
	if t.Reasoning != "" {
		s.blocks[1] = true
		out = append(out, msg.StreamEvent{Kind: msg.EventThinkingDelta, Index: 1, Thinking: t.Reasoning})
	}
	if t.Refusal != "" {
		s.blocks[0] = true
		out = append(out, msg.StreamEvent{Kind: msg.EventTextDelta, Index: 0, Text: t.Refusal})
		shared.Note(s.rep, wire, "stream.refusal", loss.Degraded, "refusal represented as text")
	}
	for _, c := range t.Calls {
		out = append(out, s.tool(c)...)
	}
	return out
}

// parts reads a delta whose content is an array of typed parts; a part that is neither text nor reasoning is skipped.
func (s *streamReader) parts(raw json.RawMessage) []msg.StreamEvent {
	parts, err := shared.TextParts(raw, decodePart)
	if err != nil {
		shared.Note(s.rep, wire, "stream.content", loss.Dropped, "content delta is neither a string nor parts")
		return nil
	}
	out := []msg.StreamEvent{}
	for _, p := range parts {
		switch {
		case p.Kind == msg.PartText && p.Text != "":
			s.blocks[0] = true
			out = append(out, msg.StreamEvent{Kind: msg.EventTextDelta, Index: 0, Text: p.Text})
		case p.Kind == msg.PartThinking && p.Thinking != "":
			s.blocks[1] = true
			out = append(out, msg.StreamEvent{Kind: msg.EventThinkingDelta, Index: 1, Thinking: p.Thinking})
		}
	}
	return out
}

func (s *streamReader) tool(c call) []msg.StreamEvent {
	index := c.Index + 2
	t := s.tools[index]
	if t == nil {
		t = &toolState{}
		s.tools[index] = t
	}
	t.id += c.ID
	t.name += c.Function.Name
	if !t.started && c.Function.Arguments == "" {
		return nil
	}
	if !t.started {
		t.started = true
		s.blocks[index] = true
		return []msg.StreamEvent{{Kind: msg.EventToolCallStart, Index: index, ToolCallID: t.id, ToolName: t.name, ArgsDelta: c.Function.Arguments}}
	}
	return []msg.StreamEvent{{Kind: msg.EventToolCallDelta, Index: index, ArgsDelta: c.Function.Arguments}}
}

func (s *streamReader) closeBlocks() []msg.StreamEvent {
	out := []msg.StreamEvent{}
	indices := make([]int, 0, len(s.tools))
	for index := range s.tools {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	for _, index := range indices {
		t := s.tools[index]
		if !t.started {
			t.started = true
			s.blocks[index] = true
			out = append(out, msg.StreamEvent{Kind: msg.EventToolCallStart, Index: index, ToolCallID: t.id, ToolName: t.name})
		}
	}
	indices = indices[:0]
	for index := range s.blocks {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	for _, index := range indices {
		out = append(out, msg.StreamEvent{Kind: msg.EventContentStop, Index: index})
	}
	clear(s.blocks)
	return out
}

type streamWriter struct {
	out     *shared.Writer
	rep     *loss.Report
	id      string
	model   route.ModelID
	started bool
	stopped bool
	tools   map[int]int
}

func (*Codec) NewStreamEncoder(w io.Writer) shared.StreamEncoder {
	s := &streamWriter{out: shared.NewWriter(w), rep: &loss.Report{}, tools: map[int]int{}}
	return &shared.Encoder{Writer: s.out, Encode: s.write, Report: s.rep}
}

func (s *streamWriter) write(ev msg.StreamEvent) error {
	if s.stopped {
		return io.ErrClosedPipe
	}
	if err := s.start(ev); err != nil {
		return err
	}
	if ev.Signature != "" {
		shared.Note(s.rep, wire, "thinking.signature", loss.Dropped, "chat has no signature field")
	}
	switch ev.Kind {
	case msg.EventContentStart:
		return s.initial(ev)
	case msg.EventTextDelta:
		return s.chunk(map[string]any{"content": ev.Text}, nil, nil)
	case msg.EventThinkingDelta:
		return s.thinking(ev.Thinking)
	case msg.EventToolCallStart, msg.EventToolCallDelta:
		return s.tool(ev)
	default:
		return s.lifecycle(ev)
	}
}

func (s *streamWriter) start(ev msg.StreamEvent) error {
	if s.started {
		return nil
	}
	s.started = true
	s.id = ev.ID
	s.model = ev.Model
	return s.chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
}
func (s *streamWriter) initial(ev msg.StreamEvent) error {
	if ev.Thinking != "" {
		return s.thinking(ev.Thinking)
	}
	if ev.Text != "" {
		return s.chunk(map[string]any{"content": ev.Text}, nil, nil)
	}
	return nil
}
func (s *streamWriter) thinking(text string) error {
	if text == "" {
		return nil
	}
	return s.chunk(map[string]any{"reasoning_content": text}, nil, nil)
}
func (s *streamWriter) lifecycle(ev msg.StreamEvent) error {
	switch ev.Kind {
	case msg.EventMessageStart, msg.EventUsage:
		if ev.Usage != nil {
			return s.chunk(nil, nil, ev.Usage)
		}
	case msg.EventMessageDelta:
		if ev.StopReason != "" {
			if err := s.chunk(map[string]any{}, encodeStop(ev.StopReason, s.rep), nil); err != nil {
				return err
			}
		}
		if ev.Usage != nil {
			return s.chunk(nil, nil, ev.Usage)
		}
	case msg.EventMessageStop:
		s.stopped = true
		return s.out.Raw("", "[DONE]")
	case msg.EventError:
		return s.out.Frame("", map[string]any{"error": map[string]any{"message": ev.Error, "type": "api_error"}})
	}
	return nil
}

func (s *streamWriter) tool(ev msg.StreamEvent) error {
	index, ok := s.tools[ev.Index]
	if !ok {
		index = len(s.tools)
		s.tools[ev.Index] = index
	}
	f := map[string]any{"arguments": ev.ArgsDelta}
	c := map[string]any{"index": index, "function": f}
	if ev.Kind == msg.EventToolCallStart {
		f["name"] = ev.ToolName
		c["id"] = ev.ToolCallID
		c["type"] = "function"
	}
	return s.chunk(map[string]any{"tool_calls": []any{c}}, nil, nil)
}

func (s *streamWriter) chunk(delta map[string]any, finish any, u *meter.Usage) error {
	choices := []any{}
	if delta != nil {
		choices = append(choices, map[string]any{"index": 0, "delta": delta, "finish_reason": finish})
	}
	o := map[string]any{"id": s.id, "model": s.model, "object": "chat.completion.chunk", "created": 0, "choices": choices}
	if u != nil {
		o["usage"] = usageOf(*u)
	}
	return s.out.Frame("", o)
}

func (s *streamReader) finishReason(reason string) msg.StopReason {
	stop := decodeStop(reason, nil)
	if stop == msg.StopEndTurn && len(s.tools) > 0 {
		return msg.StopToolUse
	}
	return stop
}
