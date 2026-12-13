package workflow

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func benchRunner(b *testing.B, slots int) *Runner {
	b.Helper()
	raw := []byte(`{"items":["ok"]}`)
	r, err := New(Config{
		Slots: slots,
		Launch: func(_ context.Context, _ subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			return subagents.Completion{Status: status.DispatchOK, Structured: raw}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	return r
}

func BenchmarkFanOut50(b *testing.B) {
	r := benchRunner(b, 50)
	steps := make([]Step[wavePayload, wavePayload], 50)
	for i := range steps {
		steps[i] = LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly())
	}
	fo, err := FanOut(r, Options[wavePayload]{Merge: mergePayloads}, steps...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := fo.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("FanOut50: %+v %v", res, err)
		}
	}
}

func BenchmarkChain5(b *testing.B) {
	r := benchRunner(b, 4)
	nodes := make([]GoroutineNode[wavePayload], 5)
	for i := range nodes {
		k := ids.OrderKey(fmt.Sprintf("n%d", i+1))
		var after []ids.OrderKey
		if i > 0 {
			after = []ids.OrderKey{ids.OrderKey(fmt.Sprintf("n%d", i))}
		}
		nodes[i] = GoroutineNode[wavePayload]{
			Key:   k,
			After: after,
			Step:  LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly()),
		}
	}
	step, err := GoroutinesPool(r, GoroutinesPoolOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}}, nodes...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("GoroutinesPool5: %+v %v", res, err)
		}
	}
}

func BenchmarkWaves3x5(b *testing.B) {
	r := benchRunner(b, 8)
	waves := make([]Wave[wavePayload], 3)
	for w := range waves {
		steps := make([]Step[wavePayload, wavePayload], 5)
		for i := range steps {
			steps[i] = LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly())
		}
		waves[w] = Wave[wavePayload]{Steps: steps}
	}
	step, err := Waves(r, WaveOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}}, waves...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("Waves3x5: %+v %v", res, err)
		}
	}
}

func BenchmarkTournament5(b *testing.B) {
	r := benchRunner(b, 8)
	cands := make([]Step[wavePayload, wavePayload], 5)
	for i := range cands {
		cands[i] = LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly())
	}
	step, err := Tournament(r, TournamentOptions[wavePayload]{}, cands...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("Tournament5: %+v %v", res, err)
		}
	}
}

func BenchmarkGoroutinesPool3x5(b *testing.B) {
	r := benchRunner(b, 8)
	nodes := make([]GoroutineNode[wavePayload], 0, 15)
	for tier := range 3 {
		for lane := range 5 {
			key := ids.OrderKey(fmt.Sprintf("t%d-l%d", tier, lane))
			var after []ids.OrderKey
			if tier > 0 {
				after = []ids.OrderKey{ids.OrderKey(fmt.Sprintf("t%d-l%d", tier-1, lane))}
			}
			nodes = append(nodes, GoroutineNode[wavePayload]{
				Key:   key,
				After: after,
				Step:  LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly()),
			})
		}
	}
	step, err := GoroutinesPool(r, GoroutinesPoolOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}}, nodes...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("GoroutinesPool3x5: %+v %v", res, err)
		}
	}
}

func skewedBenchRunner(b *testing.B, slots int) *Runner {
	b.Helper()
	raw := []byte(`{"items":["ok"]}`)
	r, err := New(Config{
		Slots: slots,
		Launch: func(_ context.Context, br subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			switch br.Goal {
			case "w0-l0", "w1-l1", "w2-l2", "t0-l0", "t1-l1", "t2-l2":
				time.Sleep(300 * time.Microsecond)
			default:
				time.Sleep(20 * time.Microsecond)
			}
			return subagents.Completion{Status: status.DispatchOK, Structured: raw}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	return r
}

func BenchmarkWavesSkewed3x5(b *testing.B) {
	r := skewedBenchRunner(b, 5)
	waves := make([]Wave[wavePayload], 3)
	for w := range waves {
		steps := make([]Step[wavePayload, wavePayload], 5)
		for lane := range steps {
			steps[lane] = LeafWith[wavePayload, wavePayload](r, fmt.Sprintf("w%d-l%d", w, lane), WithReadOnly())
		}
		waves[w] = Wave[wavePayload]{Steps: steps}
	}
	step, err := Waves(r, WaveOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}}, waves...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("WavesSkewed3x5: %+v %v", res, err)
		}
	}
}

func BenchmarkGoroutinesPoolSkewed3x5(b *testing.B) {
	r := skewedBenchRunner(b, 5)
	nodes := make([]GoroutineNode[wavePayload], 0, 15)
	for tier := range 3 {
		for lane := range 5 {
			key := ids.OrderKey(fmt.Sprintf("t%d-l%d", tier, lane))
			var after []ids.OrderKey
			if tier > 0 {
				after = []ids.OrderKey{ids.OrderKey(fmt.Sprintf("t%d-l%d", tier-1, lane))}
			}
			nodes = append(nodes, GoroutineNode[wavePayload]{
				Key:   key,
				After: after,
				Step:  LeafWith[wavePayload, wavePayload](r, string(key), WithReadOnly()),
			})
		}
	}
	step, err := GoroutinesPool(r, GoroutinesPoolOptions[wavePayload]{FanOut: Options[wavePayload]{Merge: mergePayloads}}, nodes...)
	if err != nil {
		b.Fatal(err)
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("GoroutinesPoolSkewed3x5: %+v %v", res, err)
		}
	}
}

func BenchmarkProviderSlotsFastPath(b *testing.B) {
	raw := []byte(`{"items":["ok"]}`)
	r, err := New(Config{
		Slots:         8,
		ProviderSlots: map[string]int{"databricks": 4},
		Launch: func(_ context.Context, _ subagents.Brief, _ string, _ []byte) (subagents.Completion, error) {
			return subagents.Completion{Status: status.DispatchOK, Structured: raw}, nil
		},
		Lease:     func(_ context.Context, _ string) (string, func(), error) { return "", func() {}, nil },
		Diff:      func(_ context.Context, _, _ string) (string, error) { return "", nil },
		CheckOwns: func(_ []subagents.Brief) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	ov := route.Overlay{Provider: "databricks"}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		slot, err := r.acquire(ctx, "bench-1", ov)
		if err != nil {
			b.Fatal(err)
		}
		r.release(&slot)
	}
}
