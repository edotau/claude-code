package remember

import (
	"fmt"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

// BenchmarkStopUntagged is a turn end with no tagged learning, after the day's meditate pass has run.
func BenchmarkStopUntagged(b *testing.B) {
	opts, repo := benchMemory(b)
	stop := func(i int) event.HookInput {
		return event.HookInput{
			Event: event.Stop, SessionID: "stop-session", CWD: repo,
			LastAssistantMessage: fmt.Sprintf("Updated the widget proxy cache path (%d).", i),
		}
	}
	if _, err := New(opts).Handle(b.Context(), stop(-2)); err != nil {
		b.Fatal(err)
	}
	benchEvent(b, opts, event.ActionAllow, stop)
}
