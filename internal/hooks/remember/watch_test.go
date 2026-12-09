package remember

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
)

// wrote is the PostToolUse payload of a Write to path.
func wrote(path string) event.HookInput {
	return event.HookInput{
		Event: event.PostToolUse, SessionID: "s1", ToolName: "Write", ToolInput: map[string]any{"file_path": path},
	}
}

func TestWriteUnderMemoryReindexesAndRegeneratesTheIndex(t *testing.T) {
	opts := memoryFixture(t, nil)
	note := filepath.Join(opts.MemoryDir, "notes", "widget-cache.md")
	writeFile(t, note, widgetNote)
	dec := handle(t, opts, wrote(note))
	if dec.Action != event.ActionNotify || !strings.Contains(dec.SystemMessage, "reindexed notes/widget-cache.md") {
		t.Fatalf("write of a new note = %s %q, want a reindex notice", dec.Action, dec.SystemMessage)
	}
	index, err := os.ReadFile(filepath.Join(opts.MemoryDir, bank.IndexFile))
	if err != nil || !strings.Contains(string(index), "widget-cache") {
		t.Fatalf("MEMORY.md = (%q, %v), want a row for the new note", index, err)
	}
	recalled := handle(t, opts, event.HookInput{Event: event.UserPromptSubmit, Prompt: "widget resize"})
	if !strings.Contains(recalled.AdditionalContext, "widget-cache") {
		t.Fatal("a note written this turn is not recalled on the next prompt")
	}
	if again := handle(t, opts, wrote(note)); again.Action != event.ActionAllow {
		t.Fatalf("an unchanged file = %s %q, want a silent allow", again.Action, again.SystemMessage)
	}
	outside := filepath.Join(t.TempDir(), "elsewhere.md")
	writeFile(t, outside, widgetNote)
	if dec := handle(t, opts, wrote(outside)); dec.Action != event.ActionAllow {
		t.Fatalf("a write outside the bank = %s, want allow", dec.Action)
	}
}

func TestWriteUnderReportsNamesMissingSections(t *testing.T) {
	opts := memoryFixture(t, nil)
	head := "---\nname: widget-audit\ndescription: Audit of the widget cache\nmetadata:\n  type: report\n---\n\n"
	report := filepath.Join(opts.MemoryDir, "reports", "2026-01-02-widget-audit.md")
	writeFile(t, report, head+"## Question\n\nWhy does resize fail?\n")
	dec := handle(t, opts, wrote(report))
	for _, section := range (memo.Report{}).Sections()[1:] {
		if !strings.Contains(dec.SystemMessage, section) {
			t.Fatalf("notice %q does not name the missing %s section", dec.SystemMessage, section)
		}
	}
	if strings.Contains(dec.SystemMessage, "Question,") {
		t.Fatalf("notice %q names a section the report has", dec.SystemMessage)
	}
	full := memo.Report{Question: "q", Method: "m", Findings: "f", Evidence: "e", Verdict: "v"}
	writeFile(t, report, head+full.Render())
	if dec := handle(t, opts, wrote(report)); strings.Contains(dec.SystemMessage, "has no") {
		t.Fatalf("a complete report still got %q", dec.SystemMessage)
	}
}

func TestWriteUnderFeedbackAdvisesOnMissingCategoryWithoutBlocking(t *testing.T) {
	opts := memoryFixture(t, nil)
	fb := filepath.Join(opts.MemoryDir, "feedback", "feedback-missing-cat.md")
	writeFile(t, fb, "---\nname: feedback-missing-cat\ndescription: Run go test -race before push\nmetadata:\n  type: feedback\n---\n\nAlways verify race tests before pushing.\n")
	dec := handle(t, opts, wrote(fb))
	if dec.Action != event.ActionNotify {
		t.Fatalf("feedback write action = %s, want advisory ActionNotify (R40)", dec.Action)
	}
	if !strings.Contains(dec.AdditionalContext, "lacks a valid metadata.category") {
		t.Fatalf("AdditionalContext = %q, want missing category advisory", dec.AdditionalContext)
	}
}
