package pi

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func BenchmarkPiStreamCoalesce1000Deltas(b *testing.B) {
	line := []byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"tok "}}`)
	now := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		st := newState()
		emitted := 0
		coal := deltaCoalescer{emit: func(_ subagents.StreamMsg) { emitted++ }}
		for range 1000 {
			st.handleEach(line, now, coal.push)
		}
		coal.flush()
		if emitted == 0 || emitted >= 100 {
			b.Fatalf("emitted = %d, want coalesced count < 100", emitted)
		}
	}
}
