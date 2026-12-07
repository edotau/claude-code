package remember

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestStopCapturesTaggedLinesAndMeditatesOncePerInterval(t *testing.T) {
	opts := memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	opts.Now = func() time.Time { return now }
	const due = "meditate is due"
	cwd := t.TempDir()
	if before := handle(t, opts, event.HookInput{Event: event.SessionStart, CWD: cwd}); !strings.Contains(before.AdditionalContext, due) {
		t.Fatalf("a bank that never meditated starts with %q, want the due line", before.AdditionalContext)
	}
	stop := event.HookInput{
		Event: event.Stop, SessionID: "s1", CWD: cwd, LastAssistantMessage: "Done.\nNOTE: the widget cache is flushed first",
	}
	if dec := handle(t, opts, stop); !strings.Contains(dec.SystemMessage, "captured 1 tagged") {
		t.Fatalf("Stop = %q, want one captured learning", dec.SystemMessage)
	}
	candidates, err := os.ReadFile(filepath.Join(opts.StateDir, "memory", candidatesFile))
	if err != nil || !strings.Contains(string(candidates), "the widget cache is flushed first") {
		t.Fatalf("candidates = (%q, %v), want the tagged line", candidates, err)
	}
	if after := handle(t, opts, event.HookInput{Event: event.SessionStart, CWD: cwd}); strings.Contains(after.AdditionalContext, due) {
		t.Fatal("meditate ran at Stop, but the next session still says it is due")
	}
	if dec := handle(t, opts, stop); strings.Contains(dec.SystemMessage, "captured") {
		t.Fatalf("the same tagged line was captured twice: %q", dec.SystemMessage)
	}
	now = now.Add(opts.MeditateEvery + 25*time.Hour)
	if later := handle(t, opts, event.HookInput{Event: event.SessionStart, CWD: cwd}); !strings.Contains(later.AdditionalContext, due) {
		t.Fatal("meditate is not due again after its interval")
	}
}
