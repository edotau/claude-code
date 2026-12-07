package ids_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
)

func TestCoordinationAndQueueRefs(t *testing.T) {
	msg := ids.ChatName("room-1").Message(5)
	if !msg.IsValid() || msg.Chat() != "room-1" || msg.Seq() != 5 || ids.ChatName("-bad").IsValid() {
		t.Fatalf("MessageID = %q", msg)
	}
	ask := ids.AskID("sess-1#ab12")
	if !ask.IsValid() || ask.Session() != "sess-1" || ids.AskID("sess-1#AB12").IsValid() {
		t.Fatalf("AskID = %q", ask)
	}

	q := ids.QueueRef("refs/land-queue/release/v1/00000000001234567890-lane_1")
	if !q.IsValid() || q.Target() != "release/v1" || q.Nanos() != "00000000001234567890" || q.Lane() != "lane_1" {
		t.Fatalf("QueueRef = (target=%q nanos=%q lane=%q valid=%v)", q.Target(), q.Nanos(), q.Lane(), q.IsValid())
	}
	if bad := ids.QueueRef("refs/land-queue/main/123-lane"); bad.IsValid() || bad.Target() != "" || bad.Lane() != "" {
		t.Fatalf("invalid QueueRef accepted: %q", bad)
	}
}
