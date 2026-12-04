package gemini

import (
	"encoding/json"
	"io"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type streamWriter struct {
	out      *shared.Writer
	rep      *loss.Report
	response msg.Response
	stopped  bool
	calls    map[int]msg.ContentPart
	order    []int
	stop     msg.StopReason
}

func (*Codec) NewStreamEncoder(w io.Writer) shared.StreamEncoder {
	s := &streamWriter{out: shared.NewWriter(w), rep: &loss.Report{}, calls: map[int]msg.ContentPart{}}
	serial := shared.NewSerial(s.write)
	return &shared.Encoder{Writer: s.out, Encode: serial.Write, Report: s.rep}
}

func (s *streamWriter) write(ev msg.StreamEvent) error {
	if s.stopped {
		return io.ErrClosedPipe
	}
	if ev.Usage != nil {
		s.response.Usage = *ev.Usage
	}
	switch ev.Kind {
	case msg.EventContentStart:
		return s.initial(ev)
	case msg.EventTextDelta:
		return s.chunk(map[string]any{"text": ev.Text}, ev.Signature)
	case msg.EventThinkingDelta:
		return s.chunk(map[string]any{"text": ev.Thinking, "thought": true}, ev.Signature)
	case msg.EventToolCallStart:
		s.calls[ev.Index] = msg.ContentPart{Kind: msg.PartToolCall, ToolCallID: ev.ToolCallID, ToolName: ev.ToolName, Text: ev.ArgsDelta, Signature: ev.Signature}
		s.order = append(s.order, ev.Index)
	case msg.EventToolCallDelta:
		p := s.calls[ev.Index]
		p.Text += ev.ArgsDelta
		s.calls[ev.Index] = p
	default:
		return s.lifecycle(ev)
	}
	return nil
}
func (s *streamWriter) initial(ev msg.StreamEvent) error {
	if ev.Thinking != "" {
		return s.chunk(map[string]any{"text": ev.Thinking, "thought": true}, ev.Signature)
	}
	if ev.Text != "" {
		return s.chunk(map[string]any{"text": ev.Text}, ev.Signature)
	}
	return nil
}
func (s *streamWriter) lifecycle(ev msg.StreamEvent) error {
	switch ev.Kind {
	case msg.EventMessageStart:
		s.response.ID = ev.ID
		s.response.Model = ev.Model
	case msg.EventContentStop:
		return s.closeCall(ev.Index)
	case msg.EventUsage:
		return s.usage()
	case msg.EventMessageDelta:
		s.stop = ev.StopReason
	case msg.EventMessageStop:
		return s.finish()
	case msg.EventError:
		return s.out.Frame("", map[string]any{"error": map[string]any{"code": 500, "status": "INTERNAL", "message": ev.Error}})
	}
	return nil
}

func (s *streamWriter) base() map[string]any {
	return map[string]any{"responseId": s.response.ID, "modelVersion": s.response.Model}
}
func (s *streamWriter) chunk(part map[string]any, signature string) error {
	if signature != "" {
		part["thoughtSignature"] = signature
	}
	o := s.base()
	o["candidates"] = []any{map[string]any{"index": 0, "content": map[string]any{"role": "model", "parts": []any{part}}}}
	return s.out.Frame("", o)
}
func (s *streamWriter) usage() error {
	o := s.base()
	o["usageMetadata"] = usageOf(s.response.Usage, s.rep)
	return s.out.Frame("", o)
}
func (s *streamWriter) closeCall(index int) error {
	p, ok := s.calls[index]
	if !ok {
		return nil
	}
	delete(s.calls, index)
	if p.Text == "" {
		p.Text = "{}"
	}
	args := shared.ObjectArgs(shared.Arguments(p.Text), wire, s.rep)
	return s.chunk(map[string]any{"functionCall": functionCall{ID: p.ToolCallID, Name: p.ToolName, Args: args}}, p.Signature)
}
func (s *streamWriter) finish() error {
	for _, index := range s.order {
		if err := s.closeCall(index); err != nil {
			return err
		}
	}
	o := s.base()
	o["candidates"] = []any{map[string]any{"index": 0, "finishReason": encodeStop(s.stop, s.rep),
		"content": map[string]any{"role": "model", "parts": []json.RawMessage{}}}}
	o["usageMetadata"] = usageOf(s.response.Usage, s.rep)
	s.stopped = true
	return s.out.Frame("", o)
}
