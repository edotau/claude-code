package mask

import (
	"fmt"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/store/statefile"
)

func BenchmarkReducersReadDisabled(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("CLAUDE_REDUCERS", "")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if statefile.ReadReducers(dir).Has(statefile.ReducerOutputCompact) {
			b.Fatal("expected reducers disabled by default")
		}
	}
}

func BenchmarkCompactVerboseOutput200Lines(b *testing.B) {
	var sb strings.Builder
	for i := range 190 {
		fmt.Fprintf(&sb, "=== RUN   TestWorkerCase%03d\n--- PASS: TestWorkerCase%03d (0.01s)\n", i, i)
	}
	sb.WriteString("--- FAIL: TestCriticalRegression (0.04s)\n    worker_test.go:88: expected 200 got 503\nFAIL\n")
	raw := sb.String()
	in := event.HookInput{
		Event:     event.PostToolUse,
		ToolName:  "Bash",
		ToolInput: map[string]any{"command": "go test -v ./..."},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, changed := compactVerboseOutput(in, raw, 0, 0)
		if !changed {
			b.Fatal("expected verbose test output to compact")
		}
		if s, ok := out.(string); !ok || !strings.Contains(s, "TestCriticalRegression") {
			b.Fatal("compacted output must retain failing test diagnostic")
		}
	}
}
