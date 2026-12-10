package coord

import (
	"fmt"
	"testing"

	"github.com/edotau/claude-code/internal/core/subagents"
)

func BenchmarkUnreadForUnchanged(b *testing.B) {
	store := NewStore(b.TempDir())
	for i := range 50 {
		if err := store.Send(subagents.Message{
			From: "claude",
			To:   "@gemini",
			Text: fmt.Sprintf("bench message %d", i),
		}); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := store.UnreadFor("gemini", "bench-session"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		msgs, err := store.UnreadFor("gemini", "bench-session")
		if err != nil {
			b.Fatal(err)
		}
		if len(msgs) != 0 {
			b.Fatalf("unexpected unread count: %d", len(msgs))
		}
	}
}
