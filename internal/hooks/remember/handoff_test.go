package remember

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// compacted runs one session up to its compaction: a note recalled, a guidance section seen, then PreCompact.
func compacted(t *testing.T) (opts Options, in event.HookInput, handoff string) {
	t.Helper()
	opts = memoryFixture(t, map[string]string{"notes/widget-cache.md": widgetNote})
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
	in = event.HookInput{
		Event: event.PreCompact, SessionID: "sess1234-rest", TranscriptPath: transcript, Trigger: "auto", CWD: t.TempDir(),
	}
	if shown := handle(t, opts, widgetPrompt(in.SessionID)); !strings.Contains(shown.AdditionalContext, "widget-cache") {
		t.Fatalf("setup: the note was not recalled before the compaction: %q", shown.AdditionalContext)
	}
	if err := instruction.RecordSeen(opts.StateDir, in.SessionID, []instruction.SectionID{"rules/widgets.md#Resize"}); err != nil {
		t.Fatal(err)
	}
	handle(t, opts, in)
	return opts, in, filepath.Join(opts.MemoryDir, handoffsDir, "2026-01-02-session-sess1234.md")
}

// widgetPrompt is a prompt that shares two words with the widget note.
func widgetPrompt(session string) event.HookInput {
	return event.HookInput{Event: event.UserPromptSubmit, SessionID: session, Prompt: "why does the widget resize fail"}
}

func TestPreCompactWritesTheHandoffTheNextSessionStartNames(t *testing.T) {
	opts, in, path := compacted(t)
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

func TestPreCompactHandoffListsWhatWasRecalledAndClearsTheStores(t *testing.T) {
	opts, in, path := compacted(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("handoff file: %v", err)
	}
	recalled := string(raw)[strings.Index(string(raw), "## Recalled"):]
	for _, want := range []string{"widget-cache.md", "rules/widgets.md#Resize"} {
		if !strings.Contains(recalled, want) {
			t.Fatalf("the handoff's Recalled section lacks %q:\n%s", want, recalled)
		}
	}
	if strings.Contains(recalled, "Flush the widget cache first") {
		t.Fatal("the handoff copied a note body; it carries pointers only")
	}
	if left := instruction.LoadSeen(opts.StateDir, in.SessionID); len(left) != 0 {
		t.Fatalf("guidance seen store after the compaction = %v, want it cleared", left)
	}
	if again := handle(t, opts, widgetPrompt(in.SessionID)); !strings.Contains(again.AdditionalContext, "widget-cache") {
		t.Fatal("after the compaction the note is not offered again: the window is empty, the store must be too")
	}
}
