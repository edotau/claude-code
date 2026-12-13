package remember

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestSessionStartCarriesIndexPointersAndActiveContext(t *testing.T) {
	opts := memoryFixture(t, map[string]string{
		"notes/widget-cache.md": widgetNote,
		"activeContext.md":      "# Active Context\n\n## Current Focus\n\n- finishing the widget resize\n",
	})
	dec := handle(t, opts, event.HookInput{Event: event.SessionStart, SessionID: "s1", CWD: t.TempDir()})
	got := dec.AdditionalContext
	// The note is Global and outside any repo: the host loads MEMORY.md's Global rows itself, so none is repeated.
	if dec.Action != event.ActionContext || !strings.Contains(got, "<memory-index>") || strings.Contains(got, "widget-cache") {
		t.Fatalf("SessionStart = %s %q, want the index block without the host-loaded Global row", dec.Action, got)
	}
	if strings.Contains(got, "Flush the widget cache first") {
		t.Fatal("SessionStart injected a note body; the index carries pointers only")
	}
	if !strings.Contains(got, "<active-context>") || !strings.Contains(got, "finishing the widget resize") {
		t.Fatalf("SessionStart = %q, want the active context section", got)
	}
	if len(got) > opts.IndexBytes+defaultIndexBytes+activeContextBytes+512 {
		t.Fatalf("SessionStart injected %d bytes, over the index and active-context budgets", len(got))
	}
}

func TestSessionStartOnAnEmptyBankHasNoIndexRowsOrActiveContext(t *testing.T) {
	opts := memoryFixture(t, nil)
	got := handle(t, opts, event.HookInput{Event: event.SessionStart, SessionID: "s1", CWD: t.TempDir()}).AdditionalContext
	if strings.Contains(got, "<active-context>") || strings.Contains(got, ".md)") {
		t.Fatalf("SessionStart on an empty bank = %q, want no pointer row and no active context", got)
	}
}
