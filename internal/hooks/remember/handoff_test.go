package remember

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestPreCompactWritesTheHandoffTheNextSessionStartNames(t *testing.T) {
	opts := memoryFixture(t, nil)
	opts.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	transcript := filepath.Join(t.TempDir(), "transcript.jsonl")
	writeFile(t, transcript, strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"ship the widget resize"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[` +
			`{"type":"text","text":"DECISION: flush the cache first\nNEXT: add the resize check"},` +
			`{"type":"tool_use","name":"Edit","input":{"file_path":"/work/widget/cache.go"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"ok"}]}}`,
		`not json`,
	}, "\n")+"\n")
	in := event.HookInput{
		Event: event.PreCompact, SessionID: "sess1234-rest", TranscriptPath: transcript, Trigger: "auto", CWD: t.TempDir(),
	}
	handle(t, opts, in)
	path := filepath.Join(opts.MemoryDir, handoffsDir, "2026-01-02-session-sess1234.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("handoff file: %v", err)
	}
	for _, want := range []string{"ship the widget resize", "/work/widget/cache.go", "flush the cache first", "add the resize check", "compaction: auto"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("handoff lacks %q:\n%s", want, raw)
		}
	}
	if strings.Contains(string(raw), "tool_result") {
		t.Fatal("a tool result was taken for a prompt")
	}
	log, err := os.ReadFile(filepath.Join(opts.StateDir, "memory", compactionsFile))
	if err != nil || !strings.Contains(string(log), "sess1234-rest") {
		t.Fatalf("compactions log = (%q, %v), want a row for the session", log, err)
	}
	start := handle(t, opts, event.HookInput{Event: event.SessionStart, SessionID: in.SessionID, CWD: in.CWD})
	if !strings.Contains(start.AdditionalContext, path) {
		t.Fatalf("the session's next start = %q, want the handoff path", start.AdditionalContext)
	}
	other := handle(t, opts, event.HookInput{Event: event.SessionStart, SessionID: "another", CWD: in.CWD})
	if strings.Contains(other.AdditionalContext, path) {
		t.Fatal("another session was pointed at this session's handoff")
	}
}
