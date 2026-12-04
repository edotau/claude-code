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

func TestRecorderRoundTripAndSummarize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	rec := telemetry.NewRecorder(path)

	if empty, err := rec.Summarize(time.Time{}); err != nil || len(empty) != 0 {
		t.Fatalf("empty Summarize = (%v, %v), want empty nil", empty, err)
	}

	since := time.Now().UTC().Add(-time.Minute)
	old := telemetry.Event{
		Timestamp: since.Add(-time.Hour), Kind: "hook", Name: "mod", SubKind: "start", ElapsedMS: 999, Bytes: 999,
	}
	if err := rec.Record(old); err != nil {
		t.Fatalf("Record old: %v", err)
	}
	hooks := []telemetry.HookTiming{
		{Module: "mod", Event: "start", ElapsedMS: 10, BytesAdded: 100},
		{Module: "mod", Event: "start", ElapsedMS: 20, BytesAdded: 200},
		{Module: "mod", Event: "start", ElapsedMS: 30, BytesAdded: 300, Overrun: true},
		{Module: "mod", Event: "start", ElapsedMS: 40, BytesAdded: 400, Error: "boom"},
	}
	for _, h := range hooks {
		if err := rec.RecordHook(h); err != nil {
			t.Fatalf("RecordHook: %v", err)
		}
	}
	if err := rec.RecordDispatch(telemetry.DispatchTiming{
		DispatchID: ids.DispatchID("20261204T120000.000-claude"),
		Agent:      "claude", Runner: "pi", Model: "m1", ElapsedMS: 55, Status: status.DispatchFailed,
	}); err != nil {
		t.Fatalf("RecordDispatch: %v", err)
	}

	got, err := rec.Summarize(since)
	if err != nil || len(got) != 2 {
		t.Fatalf("Summarize = (%+v, %v), want 2 summaries", got, err)
	}
	// Summaries are sorted by Kind/Name/SubKind/Model: "dispatch" precedes "hook".
	if got[0].Kind != "dispatch" || got[0].Errors != 1 || got[0].Model != "m1" {
		t.Fatalf("dispatch summary = %+v", got[0])
	}
	h := got[1]
	if h.Kind != "hook" || h.Count != 4 || h.Overruns != 1 || h.Errors != 1 || h.P50MS != 20 || h.P95MS != 40 || h.P50Bytes != 200 || h.P95Bytes != 400 {
		t.Fatalf("hook summary = %+v", h)
	}
}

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
