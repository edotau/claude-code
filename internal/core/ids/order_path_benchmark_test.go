package ids_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
)

var (
	benchStepID   = ids.StepID("run-20261211T090000.000-a1b2c3/1.2a/implement/2.shard-east")
	benchQueueRef = ids.QueueRef("refs/land-queue/main/01765443600000000000-core-perf")
	benchPlanID   = ids.PlanID("2026-12-11-core-performance-benchmarks")
)

func BenchmarkStepIDIsValid(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !benchStepID.IsValid() {
			b.Fatal("expected valid step id")
		}
	}
}

func BenchmarkQueueRefParts(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !benchQueueRef.IsValid() || benchQueueRef.Target() != "main" || benchQueueRef.Lane() != "core-perf" {
			b.Fatal("unexpected queue ref parts")
		}
	}
}

func BenchmarkPlanIDParts(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !benchPlanID.IsValid() || benchPlanID.Date() != "2026-12-11" || benchPlanID.Slug() == "" {
			b.Fatal("unexpected plan id parts")
		}
	}
}
