package statusline

import (
	"context"
	"os"
	"testing"
)

func sampleStatuslineInput(cwd string) Input {
	var in Input
	in.Model.ID = "claude-fable-5-2-pre-efs-zdr"
	in.Workspace.CurrentDir = cwd
	in.ContextWindow.ContextWindowSize = 1_000_000
	in.ContextWindow.UsedPercentage = 24.5
	return in
}

func BenchmarkRenderGradientWorktree(b *testing.B) {
	cwd, err := os.Getwd()
	if err != nil {
		b.Fatal(err)
	}
	in := sampleStatuslineInput(cwd)
	b.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18765/p/gw-digitalbtd-digitalbtd-user-qa")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if line := RenderGradient(in, true); line == "" {
			b.Fatal("empty gradient line")
		}
	}
}

func BenchmarkReadStateCompact(b *testing.B) {
	ctx := context.Background()
	st := Read(ctx, "")
	if !st.HasLedger {
		b.Skip("live usage ledger unavailable")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if got := Read(ctx, ""); !got.HasLedger {
			b.Fatal("expected ledger state")
		}
	}
}
