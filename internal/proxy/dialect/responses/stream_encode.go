package responses

import (
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type outputState struct {
	part   msg.ContentPart
	text   strings.Builder
	id     string
	index  int
	closed bool
}
type streamWriter struct {
	out      *shared.Writer
	rep      *loss.Report
	started  bool
	stopped  bool
	sequence int
	response msg.Response
	blocks   map[int]*outputState
	order    []int
}

func (*Codec) NewStreamEncoder(w io.Writer) shared.StreamEncoder {
	s := &streamWriter{out: shared.NewWriter(w), rep: &loss.Report{}, blocks: map[int]*outputState{}}
	return &shared.Encoder{Writer: s.out, Encode: s.write, Report: s.rep}
}

func (s *streamWriter) send(typ string, o map[string]any) error {
	o["type"] = typ
	o["sequence_number"] = s.sequence
	s.sequence++
	return s.out.Frame(typ, o)
}

func (s *streamWriter) write(ev msg.StreamEvent) error {
	if s.stopped {
		return io.ErrClosedPipe
	}
	if err := s.start(ev); err != nil {
		return err
	}
	s.account(ev)
	switch ev.Kind {
	case msg.EventContentStart:
		return s.initial(ev)
	case msg.EventToolCallStart, msg.EventToolCallDelta, msg.EventTextDelta, msg.EventThinkingDelta:
		return s.delta(ev)
	case msg.EventContentStop:
		return s.closeBlock(ev.Index)
	case msg.EventMessageDelta:
		s.response.StopReason = ev.StopReason
	case msg.EventMessageStop:
		return s.finish()
	case msg.EventError:
		return s.send("error", map[string]any{"code": "server_error", "message": ev.Error})
	}
	return nil
}

func (s *streamWriter) open(ev msg.StreamEvent) (*outputState, error) {
	if b := s.blocks[ev.Index]; b != nil {
		return b, nil
	}
	kind := msg.PartText
	if ev.Kind == msg.EventThinkingDelta {
		kind = msg.PartThinking
	}
	if ev.Kind == msg.EventToolCallStart || ev.Kind == msg.EventToolCallDelta {
		kind = msg.PartToolCall
	}
	b := &outputState{part: msg.ContentPart{Kind: kind, ToolCallID: ev.ToolCallID, ToolName: ev.ToolName}, index: len(s.order)}
	b.id = fmt.Sprintf("item_%d", b.index)
	s.blocks[ev.Index] = b
	s.order = append(s.order, ev.Index)
	o := s.item(b)
	o["status"] = "in_progress"
	if err := s.send("response.output_item.added", map[string]any{"output_index": b.index, "item": o}); err != nil {
		return b, err
	}
	if kind == msg.PartText {
		err := s.send("response.content_part.added", map[string]any{"output_index": b.index, "item_id": b.id, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
		return b, err
	}
	if kind == msg.PartThinking {
		err := s.send("response.reasoning_summary_part.added", map[string]any{"output_index": b.index, "item_id": b.id, "summary_index": 0,
			"part": map[string]any{"type": "summary_text", "text": ""}})
		return b, err
	}
	return b, nil
}

func (s *streamWriter) delta(ev msg.StreamEvent) error {
	if ev.Kind == msg.EventThinkingDelta && ev.Thinking == "" {
		return nil
	}
	b, err := s.open(ev)
	if err != nil {
		return err
	}
	o := map[string]any{"item_id": b.id, "output_index": b.index}
	typ := "response.output_text.delta"
	delta := ev.Text
	switch b.part.Kind {
	case msg.PartText:
		b.text.WriteString(ev.Text)
		o["content_index"] = 0
	case msg.PartThinking:
		typ = "response.reasoning_summary_text.delta"
		delta = ev.Thinking
		b.text.WriteString(delta)
		o["summary_index"] = 0
	case msg.PartToolCall:
		typ = "response.function_call_arguments.delta"
		delta = ev.ArgsDelta
		b.text.WriteString(delta)
	}
	if delta == "" {
		return nil
	}
	o["delta"] = delta
	return s.send(typ, o)
}

func (s *streamWriter) item(b *outputState) map[string]any {
	p, text := b.part, b.text.String()
	switch p.Kind {
	case msg.PartToolCall:
		return map[string]any{"id": b.id, "type": "function_call", "call_id": p.ToolCallID, "name": p.ToolName, "arguments": text}
	case msg.PartThinking:
		return map[string]any{"id": b.id, "type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": text}}}
	default:
		return map[string]any{"id": b.id, "type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
	}
}

func (s *streamWriter) closeBlock(index int) error {
	b := s.blocks[index]
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	o := map[string]any{"item_id": b.id, "output_index": b.index}
	switch b.part.Kind {
	case msg.PartToolCall:
		o["arguments"] = b.text.String()
		if err := s.send("response.function_call_arguments.done", o); err != nil {
			return err
		}
	case msg.PartText:
		o["content_index"] = 0
		o["text"] = b.text.String()
		if err := s.send("response.output_text.done", o); err != nil {
			return err
		}
	case msg.PartThinking:
		o["summary_index"] = 0
		o["text"] = b.text.String()
		if err := s.send("response.reasoning_summary_text.done", o); err != nil {
			return err
		}
	}
	return s.send("response.output_item.done", map[string]any{"output_index": b.index, "item": s.item(b)})
}

func (s *streamWriter) finish() error {
	output := []any{}
	for _, index := range s.order {
		if err := s.closeBlock(index); err != nil {
			return err
		}
		output = append(output, s.item(s.blocks[index]))
	}
	o := responseObject(s.response, s.rep)
	o["output"] = output
	typ := "response.completed"
	if o["status"] == "incomplete" {
		typ = "response.incomplete"
	}
	if o["status"] == "failed" {
		typ = "response.failed"
	}
	s.stopped = true
	return s.send(typ, map[string]any{"response": o})
}

func (s *streamWriter) start(ev msg.StreamEvent) error {
	if s.started {
		return nil
	}
	s.started = true
	s.response.ID = ev.ID
	s.response.Model = ev.Model
	o := responseObject(s.response, s.rep)
	o["status"] = "in_progress"
	return s.send("response.created", map[string]any{"response": o})
}
func (s *streamWriter) initial(ev msg.StreamEvent) error {
	if ev.Thinking != "" {
		ev.Kind = msg.EventThinkingDelta
		return s.delta(ev)
	}
	if ev.Text != "" {
		ev.Kind = msg.EventTextDelta
		return s.delta(ev)
	}
	return nil
}

func (s *streamWriter) account(ev msg.StreamEvent) {
	if ev.Signature != "" {
		shared.Note(s.rep, wire, "thinking.signature", loss.Dropped, "Responses summaries have no signature")
	}
	if ev.Usage != nil {
		s.response.Usage = *ev.Usage
	}
}
