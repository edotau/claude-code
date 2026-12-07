package telemetry_test

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/observe/telemetry"
)

func TestRecorderValidationAndMalformedLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	rec := telemetry.NewRecorder(path)

	bad := []telemetry.Event{
		{Kind: "", Name: "mod"},
		{Kind: "hook", Name: "   "},
		{Kind: "hook", Name: "mod", ElapsedMS: -1},
		{Kind: "hook", Name: "mod", ElapsedMS: math.NaN()},
		{Kind: "hook", Name: "mod", ElapsedMS: math.Inf(1)},
		{Kind: "hook", Name: "mod", Bytes: -5},
		{Kind: "dispatch", Name: "a", Status: status.DispatchStatus("bogus")},
		{Kind: "dispatch", Name: "a", DispatchID: ids.DispatchID("bad-id")},
	}
	for i, e := range bad {
		if err := rec.Record(e); err == nil {
			t.Fatalf("bad event %d unexpectedly succeeded: %+v", i, e)
		}
	}

	if err := os.WriteFile(path, []byte("{bad-json\n"), 0o600); err != nil {
		t.Fatalf("write malformed log: %v", err)
	}
	if _, err := rec.Summarize(time.Time{}); err == nil {
		t.Fatal("expected error summarizing malformed telemetry log")
	}
}
