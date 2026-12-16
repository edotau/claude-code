package anthropic

import (
	"encoding/json"
	"io"
	"sync"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type frame struct {
	Type    string          `json:"type"`
	Index   int             `json:"index"`
	Message response        `json:"message"`
	Block   json.RawMessage `json:"content_block"`
	Delta   struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
		Partial   string `json:"partial_json"`
		Stop      string `json:"stop_reason"`
	} `json:"delta"`
	Usage usage `json:"usage"`
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (*Codec) NewStreamDecoder(r io.Reader) shared.StreamDecoder {
	d := &streamState{}
	return &shared.Decoder{Reader: shared.NewReader(r), Decode: d.decode, Report: &d.rep}
}

type streamState struct {
	rep     loss.Report
	current usage
	one     [1]msg.StreamEvent
}

func (d *streamState) decode(f shared.Frame) ([]msg.StreamEvent, error) {
	events, err := decodeFrame(f, &d.rep, &d.one)
	for i := range events {
		if events[i].Usage == nil {
			continue
		}
		if events[i].Kind == msg.EventMessageStart {
			d.current = usageOf(*events[i].Usage)
		}
		if events[i].Kind == msg.EventMessageDelta {
			var partial struct {
				Usage json.RawMessage `json:"usage"`
			}
			if err = json.Unmarshal(f.Data, &partial); err != nil {
				return nil, err
			}
			if len(partial.Usage) > 0 {
				if err = json.Unmarshal(partial.Usage, &d.current); err != nil {
					return nil, err
				}
			}
		}
		u := d.current.neutral()
		events[i].Usage = &u
	}
	return events, err
}

var framePool = sync.Pool{New: func() any { return new(frame) }}

func decodeFrame(f shared.Frame, rep *loss.Report, one *[1]msg.StreamEvent) ([]msg.StreamEvent, error) {
	v := framePool.Get().(*frame)
	defer func() {
		*v = frame{}
		framePool.Put(v)
	}()
	if err := json.Unmarshal(f.Data, v); err != nil {
		return nil, err
	}
	if v.Type == "" {
		v.Type = f.Event
	}
	return decodedFrame(*v, rep, one)
}

func decodedFrame(v frame, rep *loss.Report, one *[1]msg.StreamEvent) ([]msg.StreamEvent, error) {
	ev := msg.StreamEvent{Index: v.Index}
	switch v.Type {
	case "message_start":
		u := v.Message.Usage.neutral()
		ev.Kind = msg.EventMessageStart
		ev.ID = v.Message.ID
		ev.Model = v.Message.Model
		ev.Usage = &u
	case "content_block_start":
		return startBlock(v.Index, v.Block, rep)
	case "content_block_delta":
		return deltaBlock(v, rep, one), nil
	case "content_block_stop":
		ev.Kind = msg.EventContentStop
	case "message_delta":
		u := v.Usage.neutral()
		ev.Kind = msg.EventMessageDelta
		ev.StopReason = decodeStop(v.Delta.Stop, rep)
		ev.Usage = &u
	case "message_stop":
		ev.Kind = msg.EventMessageStop
	case "error":
		ev.Kind = msg.EventError
		ev.Error = v.Error.Message
	case "ping":
		return nil, nil
	default:
		shared.Note(rep, wire, "stream."+v.Type, loss.Dropped, "unknown event")
		return nil, nil
	}
	one[0] = ev
	return one[:], nil
}

func startBlock(index int, raw json.RawMessage, rep *loss.Report) ([]msg.StreamEvent, error) {
	p, err := decodePart(raw)
	if err != nil {
		return nil, err
	}
	if p.CacheControl != "" {
		shared.Note(rep, wire, "cache_control", loss.Dropped, "neutral stream has no cache-control field")
	}
	ev := msg.StreamEvent{Kind: msg.EventContentStart, Index: index}
	switch p.Kind {
	case msg.PartToolCall:
		ev.Kind = msg.EventToolCallStart
		ev.ToolCallID = p.ToolCallID
		ev.ToolName = p.ToolName
		if len(p.Arguments) > 0 && string(p.Arguments) != "{}" {
			ev.ArgsDelta = string(p.Arguments)
		}
	case msg.PartText:
		ev.Text = p.Text
	case msg.PartThinking:
		ev.Thinking = p.Thinking
		ev.Signature = p.Signature
	default:
		shared.Note(rep, wire, "stream.content_block", loss.Dropped, "neutral stream cannot carry this block")
		return nil, nil
	}
	return []msg.StreamEvent{ev}, nil
}

func deltaBlock(v frame, rep *loss.Report, one *[1]msg.StreamEvent) []msg.StreamEvent {
	ev := msg.StreamEvent{Index: v.Index}
	switch v.Delta.Type {
	case "text_delta":
		ev.Kind = msg.EventTextDelta
		ev.Text = v.Delta.Text
	case "thinking_delta":
		ev.Kind = msg.EventThinkingDelta
		ev.Thinking = v.Delta.Thinking
	case "signature_delta":
		ev.Kind = msg.EventThinkingDelta
		ev.Signature = v.Delta.Signature
	case "input_json_delta":
		ev.Kind = msg.EventToolCallDelta
		ev.ArgsDelta = v.Delta.Partial
	default:
		shared.Note(rep, wire, "stream.delta."+v.Delta.Type, loss.Dropped, "unrecognized content delta")
		return nil
	}
	one[0] = ev
	return one[:]
}

type streamWriter struct {
	out     *shared.Writer
	rep     *loss.Report
	started bool
	stopped bool
	blocks  map[int]bool
}

func (*Codec) NewStreamEncoder(w io.Writer) shared.StreamEncoder {
	s := &streamWriter{out: shared.NewWriter(w), rep: &loss.Report{}, blocks: map[int]bool{}}
	serial := shared.NewSerial(s.write)
	return &shared.Encoder{Writer: s.out, Encode: serial.Write, Report: s.rep}
}

func (s *streamWriter) write(ev msg.StreamEvent) error {
	if s.stopped {
		return io.ErrClosedPipe
	}
	if err := s.start(ev); err != nil {
		return err
	}
	switch ev.Kind {
	case msg.EventContentStart:
		return s.initial(ev)
	case msg.EventToolCallStart:
		return s.toolStart(ev)
	case msg.EventTextDelta, msg.EventThinkingDelta, msg.EventToolCallDelta:
		return s.delta(ev)
	case msg.EventContentStop:
		return s.closeBlock(ev.Index)
	case msg.EventUsage, msg.EventMessageDelta:
		return s.messageDelta(ev)
	case msg.EventMessageStop:
		s.stopped = true
		return s.send("message_stop", map[string]any{})
	case msg.EventError:
		return s.send("error", map[string]any{"error": map[string]any{"type": "api_error", "message": ev.Error}})
	}
	return nil
}

func (s *streamWriter) send(typ string, o map[string]any) error {
	o["type"] = typ
	return s.out.Frame(typ, o)
}
func (s *streamWriter) open(index int, b any) error {
	if s.blocks[index] {
		return nil
	}
	s.blocks[index] = true
	return s.send("content_block_start", map[string]any{"index": index, "content_block": b})
}

// initial opens no block for an empty start; the first delta determines the block kind.
func (s *streamWriter) initial(ev msg.StreamEvent) error {
	if ev.Thinking != "" || ev.Signature != "" {
		ev.Kind = msg.EventThinkingDelta
		return s.delta(ev)
	}
	if ev.Text != "" {
		ev.Kind = msg.EventTextDelta
		return s.delta(ev)
	}
	return nil
}
func (s *streamWriter) toolStart(ev msg.StreamEvent) error {
	b := map[string]any{"type": "tool_use", "id": ev.ToolCallID, "name": ev.ToolName, "input": map[string]any{}}
	if err := s.open(ev.Index, b); err != nil {
		return err
	}
	if ev.ArgsDelta == "" {
		return nil
	}
	ev.Kind = msg.EventToolCallDelta
	return s.delta(ev)
}
func (s *streamWriter) delta(ev msg.StreamEvent) error {
	if ev.Thinking != "" && ev.Signature != "" {
		text := ev
		text.Signature = ""
		if err := s.delta(text); err != nil {
			return err
		}
		ev.Thinking = ""
	}
	b, d := map[string]any{}, map[string]any{}
	switch ev.Kind {
	case msg.EventTextDelta:
		b["type"] = "text"
		b["text"] = ""
		d["type"] = "text_delta"
		d["text"] = ev.Text
	case msg.EventThinkingDelta:
		b["type"] = "thinking"
		b["thinking"] = ""
		d["type"] = "thinking_delta"
		d["thinking"] = ev.Thinking
		if ev.Signature != "" {
			d = map[string]any{"type": "signature_delta", "signature": ev.Signature}
		}
	case msg.EventToolCallDelta:
		d["type"] = "input_json_delta"
		d["partial_json"] = ev.ArgsDelta
	}
	if err := s.open(ev.Index, b); err != nil {
		return err
	}
	return s.send("content_block_delta", map[string]any{"index": ev.Index, "delta": d})
}

func (s *streamWriter) start(ev msg.StreamEvent) error {
	if s.started {
		return nil
	}
	s.started = true
	u := meter.Usage{}
	if ev.Usage != nil {
		u = *ev.Usage
	}
	start := map[string]any{"id": ev.ID, "type": "message", "role": "assistant", "model": ev.Model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usageOf(u)}
	return s.send("message_start", map[string]any{"message": start})
}
func (s *streamWriter) closeBlock(index int) error {
	if !s.blocks[index] {
		return nil
	}
	delete(s.blocks, index)
	return s.send("content_block_stop", map[string]any{"index": index})
}
func (s *streamWriter) messageDelta(ev msg.StreamEvent) error {
	d := map[string]any{}
	if ev.StopReason != "" {
		d["stop_reason"] = encodeStop(ev.StopReason)
	}
	o := map[string]any{"delta": d}
	if ev.Usage != nil {
		o["usage"] = usageOf(*ev.Usage)
		if ev.Usage.ReasoningTokens > 0 {
			shared.Note(s.rep, wire, "usage.reasoning_tokens", loss.Dropped, "no separate reasoning count")
		}
	}
	return s.send("message_delta", o)
}
