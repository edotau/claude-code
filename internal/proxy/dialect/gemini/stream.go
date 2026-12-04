package gemini

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type streamReader struct {
	rep      *loss.Report
	started  bool
	next     int
	active   int
	kind     msg.PartKind
	hasTools bool
}

func (*Codec) NewStreamDecoder(r io.Reader) shared.StreamDecoder {
	s := &streamReader{rep: &loss.Report{}, active: -1}
	return &shared.Decoder{Reader: shared.NewReader(r), Decode: s.decode, Report: s.rep}
}

func (s *streamReader) decode(f shared.Frame) ([]msg.StreamEvent, error) {
	var r response
	if err := json.Unmarshal(f.Data, &r); err != nil {
		return nil, err
	}
	if len(r.Error) > 0 {
		return []msg.StreamEvent{{Kind: msg.EventError, Error: string(r.Error)}}, nil
	}
	out := []msg.StreamEvent{}
	if !s.started {
		s.started = true
		out = append(out, msg.StreamEvent{Kind: msg.EventMessageStart, ID: r.ID, Model: r.Model})
	}
	content, stop, err := s.candidates(r.Candidates)
	if err != nil {
		return nil, err
	}
	out = append(out, content...)
	if r.Feedback.Block != "" {
		stop = msg.StopContentFilter
	}
	if r.Usage != nil {
		u := r.Usage.neutral()
		out = append(out, msg.StreamEvent{Kind: msg.EventUsage, Usage: &u})
	}
	if stop != "" {
		if s.hasTools && stop == msg.StopEndTurn {
			stop = msg.StopToolUse
		}
		out = append(out, s.close()...)
		out = append(out, msg.StreamEvent{Kind: msg.EventMessageDelta, StopReason: stop}, msg.StreamEvent{Kind: msg.EventMessageStop})
	}
	return out, nil
}

func (s *streamReader) close() []msg.StreamEvent {
	if s.active < 0 {
		return nil
	}
	ev := msg.StreamEvent{Kind: msg.EventContentStop, Index: s.active}
	s.active = -1
	return []msg.StreamEvent{ev}
}

func (s *streamReader) part(p msg.ContentPart) []msg.StreamEvent {
	out := []msg.StreamEvent{}
	if p.Kind != s.kind || p.Kind == msg.PartToolCall {
		out = append(out, s.close()...)
	}
	if s.active < 0 {
		s.active = s.next
		s.next++
		s.kind = p.Kind
	}
	ev := msg.StreamEvent{Index: s.active, Signature: p.Signature}
	switch p.Kind {
	case msg.PartText:
		ev.Kind = msg.EventTextDelta
		ev.Text = p.Text
	case msg.PartThinking:
		ev.Kind = msg.EventThinkingDelta
		ev.Thinking = p.Thinking
	case msg.PartToolCall:
		s.hasTools = true
		ev.Kind = msg.EventToolCallStart
		ev.ToolCallID = p.ToolCallID
		ev.ToolName = p.ToolName
		ev.ArgsDelta = shared.ArgumentText(p.Arguments)
		if ev.ToolCallID == "" {
			ev.ToolCallID = fmt.Sprintf("call_%d", s.active)
			shared.Note(s.rep, wire, "functionCall.id", loss.Degraded, "missing call ID synthesized from stream index")
		}
	default:
		shared.Note(s.rep, wire, "stream.parts", loss.Dropped, "neutral stream cannot carry this part")
		return out
	}
	out = append(out, ev)
	if p.Kind == msg.PartToolCall {
		out = append(out, s.close()...)
	}
	return out
}

func (s *streamReader) candidates(candidates []candidate) ([]msg.StreamEvent, msg.StopReason, error) {
	out := []msg.StreamEvent{}
	stop := msg.StopReason("")
	for _, c := range candidates {
		if c.Index != 0 {
			shared.Note(s.rep, wire, "stream.candidates", loss.Dropped, "only candidate zero is represented")
			continue
		}
		m, err := decodeContent(c.Content)
		if err != nil {
			return nil, stop, err
		}
		for _, p := range m.Parts {
			out = append(out, s.part(p)...)
		}
		if c.Finish != "" {
			stop = decodeStop(c.Finish, m.Parts)
		}
	}
	return out, stop, nil
}
