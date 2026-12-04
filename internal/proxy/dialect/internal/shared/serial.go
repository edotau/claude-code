package shared

import "github.com/edotau/claude-code/internal/proxy/msg"

type serialBlock struct {
	kind   msg.PartKind
	target int
	queue  []msg.StreamEvent
}

// Serial emits contiguous blocks, deferring text arriving during tools until all pending tools close.
type Serial struct {
	emit   func(msg.StreamEvent) error
	active int
	next   int
	order  []int
	blocks map[int]*serialBlock
}

func NewSerial(emit func(msg.StreamEvent) error) *Serial {
	return &Serial{emit: emit, active: -1, blocks: map[int]*serialBlock{}}
}

func (s *Serial) Write(ev msg.StreamEvent) error {
	switch ev.Kind {
	case msg.EventMessageDelta:
		if ev.StopReason != "" {
			if err := s.finish(); err != nil {
				return err
			}
		}
		return s.emit(ev)
	case msg.EventMessageStop:
		if err := s.finish(); err != nil {
			return err
		}
		return s.emit(ev)
	case msg.EventContentStart, msg.EventToolCallStart, msg.EventTextDelta, msg.EventThinkingDelta, msg.EventToolCallDelta, msg.EventContentStop:
		return s.content(ev)
	default:
		return s.emit(ev)
	}
}

func streamKind(ev msg.StreamEvent) msg.PartKind {
	switch ev.Kind {
	case msg.EventToolCallStart, msg.EventToolCallDelta:
		return msg.PartToolCall
	case msg.EventThinkingDelta:
		return msg.PartThinking
	case msg.EventContentStart:
		if ev.Thinking != "" || ev.Signature != "" {
			return msg.PartThinking
		}
		if ev.Text == "" {
			return ""
		}
	}
	return msg.PartText
}

func (s *Serial) content(ev msg.StreamEvent) error {
	if ev.Kind == msg.EventContentStop && s.blocks[ev.Index] == nil {
		return nil
	}
	kind := streamKind(ev)
	if kind == "" {
		return nil
	}
	if ev.Kind == msg.EventToolCallStart && s.active >= 0 && s.blocks[s.active].kind != msg.PartToolCall {
		if err := s.closeActive(); err != nil {
			return err
		}
	}
	b := s.blocks[ev.Index]
	if b == nil {
		b = &serialBlock{kind: kind}
		s.blocks[ev.Index] = b
		s.enqueue(ev.Index, kind)
	}
	b.queue = append(b.queue, ev)
	return s.drain()
}

func (s *Serial) enqueue(index int, kind msg.PartKind) {
	at := len(s.order)
	if kind == msg.PartToolCall {
		for i, source := range s.order {
			if s.blocks[source].kind != msg.PartToolCall {
				at = i
				break
			}
		}
	}
	s.order = append(s.order, 0)
	copy(s.order[at+1:], s.order[at:])
	s.order[at] = index
}

func (s *Serial) drain() error {
	for {
		if s.active < 0 {
			if len(s.order) == 0 {
				return nil
			}
			s.active = s.order[0]
			s.order = s.order[1:]
			s.blocks[s.active].target = s.next
			s.next++
		}
		b := s.blocks[s.active]
		if len(b.queue) == 0 {
			return nil
		}
		ev := b.queue[0]
		b.queue = b.queue[1:]
		ev.Index = b.target
		if err := s.emit(ev); err != nil {
			return err
		}
		if ev.Kind == msg.EventContentStop {
			delete(s.blocks, s.active)
			s.active = -1
		}
	}
}

func (s *Serial) closeActive() error {
	if s.active < 0 {
		return nil
	}
	ev := msg.StreamEvent{Kind: msg.EventContentStop, Index: s.blocks[s.active].target}
	if err := s.emit(ev); err != nil {
		return err
	}
	delete(s.blocks, s.active)
	s.active = -1
	return nil
}

func (s *Serial) finish() error {
	for s.active >= 0 || len(s.order) > 0 {
		if err := s.closeActive(); err != nil {
			return err
		}
		if err := s.drain(); err != nil {
			return err
		}
	}
	return nil
}
