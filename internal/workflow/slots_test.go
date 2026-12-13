package workflow

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func TestProviderSlotsCapOneProviderWhileOthersRunConcurrently(t *testing.T) {
	var dbxInflight, dbxPeak atomic.Int32
	r, err := New(Config{
		Slots:         4,
		ProviderSlots: map[string]int{"databricks": 1},
		Launch: func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			if b.Route.Provider == "databricks" {
				cur := dbxInflight.Add(1)
				for prev := dbxPeak.Load(); cur > prev && !dbxPeak.CompareAndSwap(prev, cur); prev = dbxPeak.Load() {
				}
				time.Sleep(15 * time.Millisecond)
				dbxInflight.Add(-1)
			}
			out, _ := json.Marshal(wavePayload{Items: []string{b.Goal}})
			return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	l1 := LeafWith[wavePayload, wavePayload](r, "d1", WithReadOnly(), WithRoute(route.Overlay{Provider: "databricks"}))
	l2 := LeafWith[wavePayload, wavePayload](r, "d2", WithReadOnly(), WithRoute(route.Overlay{Provider: "databricks"}))
	l3 := LeafWith[wavePayload, wavePayload](r, "a1", WithReadOnly(), WithRoute(route.Overlay{Provider: "anthropic"}))
	fo, err := FanOut(r, Options[wavePayload]{Merge: mergePayloads}, l1, l2, l3)
	if err != nil {
		t.Fatal(err)
	}
	res, err := fo.Run(t.Context(), Brief[wavePayload]{})
	if err != nil || res.Status != status.ResultOK {
		t.Fatalf("FanOut = (%+v, %v), want ok", res, err)
	}
	if peak := dbxPeak.Load(); peak != 1 {
		t.Fatalf("databricks peak inflight = %d, want 1", peak)
	}
}

func TestSpilloverRetriesOnFallbackProfileAfterRateLimit(t *testing.T) {
	var seenProfiles []string
	r, err := New(Config{
		Slots:    2,
		Cooldown: -1, // skip real sleep in unit test
		Spillover: func(_ context.Context, failed route.Overlay, _ status.ErrorKind) (route.Overlay, bool) {
			if failed.Profile == "dev" {
				failed.Profile = "qa"
				return failed, true
			}
			return route.Overlay{}, false
		},
		Launch: func(_ context.Context, b subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			seenProfiles = append(seenProfiles, string(b.Route.Profile))
			if b.Route.Profile == "dev" {
				return subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrRateLimit, Error: "429"}, nil
			}
			out, _ := json.Marshal(wavePayload{Items: []string{"recovered"}})
			return subagents.Completion{Status: status.DispatchOK, Structured: out}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	leaf := LeafWith[wavePayload, wavePayload](r, "task", WithReadOnly(),
		WithRoute(route.Overlay{Provider: "databricks", Profile: "dev"}))
	res, err := leaf.Run(t.Context(), Brief[wavePayload]{})
	if err != nil || res.Status != status.ResultOK || len(seenProfiles) != 2 || seenProfiles[1] != "qa" {
		t.Fatalf("Spillover = (%+v, %v, profiles=%v), want recovered on qa", res, err, seenProfiles)
	}
}

func TestRunnerAdaptiveSlotsBackoffOnRateLimit(t *testing.T) {
	r, err := New(Config{
		Slots: 4, MinSlots: 1, MaxSlots: 8, Cooldown: -1,
		Launch: func(_ context.Context, _ subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			return subagents.Completion{Status: status.DispatchFailed, ErrorKind: status.ErrRateLimit, Error: "429"}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	leaf := LeafWith[wavePayload, wavePayload](r, "rl", WithReadOnly())
	_, _ = leaf.Run(t.Context(), Brief[wavePayload]{})
	st := r.AdaptiveStats()
	if st.Limit >= 4 || st.Throttled != 1 {
		t.Fatalf("AdaptiveStats after 429 = %+v, want limit < 4 and throttled = 1", st)
	}
}
