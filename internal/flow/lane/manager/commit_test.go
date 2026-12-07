package manager_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/flow/lane/manager"
)

func TestAttributionDetection(t *testing.T) {
	for _, bad := range []string{
		"feat: change\n\nCo-Authored-By: Claude <bot@example.invalid>",
		"Generated with Codex",
		"fix 🤖",
	} {
		if got := manager.Attribution(bad); got == "" {
			t.Fatalf("Attribution missed %q", bad)
		}
	}
	if got := manager.Attribution("fix: tighten lane lifecycle"); got != "" {
		t.Fatalf("Attribution flagged clean message: %q", got)
	}
}
