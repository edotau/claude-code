package responses

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/proxy/dialect/internal/shared"
	"github.com/edotau/claude-code/internal/proxy/msg"
)

type frame struct {
	Type         string          `json:"type"`
	Index        int             `json:"output_index"`
	ContentIndex int             `json:"content_index"`
	SummaryIndex int             `json:"summary_index"`
	Delta        string          `json:"delta"`
	Item         json.RawMessage `json:"item"`
	Response     response        `json:"response"`
	Message      string          `json:"message"`
}
type streamReader struct {
	rep         *loss.Report
	indices     map[string]int
	toolIndices map[int]int
	blocks      map[int]bool
	hasTools    bool
}

func (*Codec) NewStreamDecoder(r io.Reader) shared.StreamDecoder {
	s := &streamReader{rep: &loss.Report{}, indices: map[string]int{}, toolIndices: map[int]int{}, blocks: map[int]bool{}}
	return &shared.Decoder{Reader: shared.NewReader(r), Decode: s.decode, Report: s.rep}
}

func (s *streamReader) index(output, content int, kind string) int {
	key := fmt.Sprintf("%d/%d/%s", output, content, kind)
	if i, ok := s.indices[key]; ok {
		return i
	}
	i := len(s.indices)
	s.indices[key] = i
	s.blocks[i] = true
	return i
}

func (s *streamReader) decode(f shared.Frame) ([]msg.StreamEvent, error) {
	var v frame
	if err := json.Unmarshal(f.Data, &v); err != nil {
		return nil, err
	}
	if v.Type == "" {
		v.Type = f.Event
	}
	return s.event(v)
}

func (s *streamReader) event(v frame) ([]msg.StreamEvent, error) {
	switch v.Type {
	case "response.created":
		return []msg.StreamEvent{{Kind: msg.EventMessageStart, ID: v.Response.ID, Model: v.Response.Model}}, nil
	case "response.output_item.added":
		return s.itemStart(v)
	case "response.output_text.delta", "response.refusal.delta":
		return []msg.StreamEvent{{Kind: msg.EventTextDelta, Index: s.index(v.Index, v.ContentIndex, "text"), Text: v.Delta}}, nil
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return []msg.StreamEvent{{Kind: msg.EventThinkingDelta, Index: s.index(v.Index, v.SummaryIndex, "thinking"), Thinking: v.Delta}}, nil
	case "response.function_call_arguments.delta":
		return []msg.StreamEvent{{Kind: msg.EventToolCallDelta, Index: s.toolIndices[v.Index], ArgsDelta: v.Delta}}, nil
	case "response.output_item.done":
		return s.itemStop(v), nil
	default:
		return s.lifecycle(v)
	}
}

func (s *streamReader) lifecycle(v frame) ([]msg.StreamEvent, error) {
	switch v.Type {
	case "response.completed", "response.incomplete", "response.failed":
		return s.complete(v), nil
	case "error":
		return []msg.StreamEvent{{Kind: msg.EventError, Error: v.Message}}, nil
	case "response.in_progress", "response.content_part.added", "response.content_part.done", "response.output_text.done",
		"response.function_call_arguments.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
		"response.reasoning_summary_text.done", "response.reasoning_text.done", "response.refusal.done":
		return nil, nil
	default:
		shared.Note(s.rep, wire, "stream."+v.Type, loss.Dropped, "unrecognized stream event")
		return nil, nil
	}
}

func (s *streamReader) itemStart(v frame) ([]msg.StreamEvent, error) {
	var t item
	if err := json.Unmarshal(v.Item, &t); err != nil {
		return nil, err
	}
	if t.Type != "function_call" {
		return nil, nil
	}
	index := s.index(v.Index, 0, "tool")
	s.toolIndices[v.Index] = index
	s.hasTools = true
	return []msg.StreamEvent{{Kind: msg.EventToolCallStart, Index: index, ToolCallID: t.CallID, ToolName: t.Name, ArgsDelta: t.Arguments}}, nil
}

func (s *streamReader) itemStop(v frame) []msg.StreamEvent {
	out := []msg.StreamEvent{}
	// Keys retain source output indices even when content indices were flattened into neutral indices.
	for key, index := range s.indices {
		var source int
		_, _ = fmt.Sscanf(key, "%d/", &source)
		if source == v.Index && s.blocks[index] {
			delete(s.blocks, index)
			out = append(out, msg.StreamEvent{Kind: msg.EventContentStop, Index: index})
		}
	}
	slices.SortFunc(out, func(a, b msg.StreamEvent) int { return cmp.Compare(a.Index, b.Index) })
	return out
}

func (s *streamReader) complete(v frame) []msg.StreamEvent {
	out := []msg.StreamEvent{}
	for _, index := range slices.Sorted(maps.Keys(s.blocks)) {
		out = append(out, msg.StreamEvent{Kind: msg.EventContentStop, Index: index})
	}
	clear(s.blocks)
	stop := decodeStop(v.Response, nil)
	if s.hasTools && stop == msg.StopEndTurn {
		stop = msg.StopToolUse
	}
	if v.Type == "response.failed" {
		out = append(out, msg.StreamEvent{Kind: msg.EventError, Error: string(v.Response.Error)})
		stop = msg.StopError
	}
	u := v.Response.Usage.neutral()
	return append(out, msg.StreamEvent{Kind: msg.EventMessageDelta, StopReason: stop, Usage: &u}, msg.StreamEvent{Kind: msg.EventMessageStop})
}
