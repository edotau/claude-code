package lane_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/dispatch/lane"
)

func TestAttributionDetection(t *testing.T) {
	for _, bad := range []string{
		"feat: change\n\nCo-Authored-By: Claude <bot@example.invalid>",
		"Generated with Codex",
		"fix 🤖",
	} {
		if got := lane.Attribution(bad); got == "" {
			t.Fatalf("Attribution missed %q", bad)
		}
	}
	if got := lane.Attribution("fix: tighten lane lifecycle"); got != "" {
		t.Fatalf("Attribution flagged clean message: %q", got)
	}
}
