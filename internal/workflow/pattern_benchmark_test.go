package workflow

import (
	"context"
	"testing"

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
	step := LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly())
	for range 4 {
		step = Chain(step, LeafWith[wavePayload, wavePayload](r, "noop", WithReadOnly()))
	}
	in := Brief[wavePayload]{Input: wavePayload{Items: []string{"seed"}}}
	b.ReportAllocs()
	for b.Loop() {
		if res, err := step.Run(b.Context(), in); err != nil || res.Status != status.ResultOK {
			b.Fatalf("Chain5: %+v %v", res, err)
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
