package event_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
)

var (
	benchToolNames   = []string{"Bash", "Edit", "Read", "Agent", "MultiEdit", "run_command", "apply_patch", "Grep"}
	benchPromptClean = event.HookInput{
		Prompt: "Benchmark internal/core packages with -benchmem across two optimization rounds and simplify.",
	}
	benchPromptTagged = event.HookInput{
		Prompt: "<system-reminder>Host injected reminder block one.</system-reminder>\n" +
			"Actual user prompt asking for core benchmarks.\n" +
			"<task-notification>Background task finished</task-notification>",
	}
	benchPatchInput = event.HookInput{
		ToolName: "apply_patch",
		ToolInput: map[string]any{
			"patch": "*** Begin Patch\n*** Update File: internal/core/event/tools.go\n@@\n- old line one\n+ new line one\n context line\n- old line two\n+ new line two\n*** End Patch\n",
		},
	}
)

func BenchmarkHookInputToolChecks(b *testing.B) {
	inputs := make([]event.HookInput, len(benchToolNames))
	for i, name := range benchToolNames {
		inputs[i] = event.HookInput{ToolName: name}
	}
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		for _, in := range inputs {
			if in.IsBash() || in.IsWrite() || in.IsRead() || in.IsAgent() {
				n++
			}
		}
		if n != 7 {
			b.Fatalf("matched %d, want 7", n)
		}
	}
}

func BenchmarkHookInputTypedPrompt(b *testing.B) {
	b.Run("Clean", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := benchPromptClean.TypedPrompt(); got == "" {
				b.Fatal("empty")
			}
		}
	})
	b.Run("Tagged", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if got := benchPromptTagged.TypedPrompt(); got != "Actual user prompt asking for core benchmarks." {
				b.Fatalf("got %q", got)
			}
		}
	})
}

func BenchmarkHookInputApplyPatchWrite(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		w, ok := benchPatchInput.ToolWrite()
		if !ok || len(w.Edits) == 0 {
			b.Fatal("expected patch edits")
		}
		_ = benchPatchInput.ToolPaths()
	}
}
