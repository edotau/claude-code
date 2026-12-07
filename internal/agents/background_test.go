package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestDispatchStreamReportsWriteFailure: a stream whose output cannot be written must not end as a clean run.
func TestDispatchStreamReportsWriteFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	preview := dispatchPreview{Plan: route.RoutePlan{Hops: []route.Hop{{Route: route.Resolved{Agent: route.AgentClaude}}}}}
	df := dispatchFlags{}
	df.rf.Format = dispatchStream
	finish := startDispatchStream(context.Background(), failingWriter{}, &df, preview)
	if df.dispatchID == "" {
		t.Fatal("stream did not fix the dispatch id before the run")
	}
	if err := finish(dispatchexec.Result{}); err == nil {
		t.Error("finish returned nil after every write failed")
	}
	df.rf.Format = "json"
	if err := startDispatchStream(context.Background(), failingWriter{}, &df, preview)(dispatchexec.Result{}); err != nil {
		t.Errorf("a non-stream format wrote to the stream: %v", err)
	}
}
