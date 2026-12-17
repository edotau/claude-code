package codemode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph"
)

func BenchmarkSliceReuse(b *testing.B) {
	root, state, args := sliceFixture(b)
	for _, mode := range []string{"Uncached", "Cold", "Disk", "Memory"} {
		b.Run(mode, func(b *testing.B) {
			q := fixtureQuery(root)
			want, err := codegraph.NewService(state).Query(b.Context(), q)
			if err != nil || len(want.Slices) != 1 {
				b.Fatalf("baseline: %+v %v", want, err)
			}
			if _, err := execSlice(b.Context(), args); err != nil {
				b.Fatal(err)
			}
			key := sliceFingerprint(state, q)
			path := filepath.Join(state, "graph", "slices", key[:2]+".json")
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				prepareSliceIteration(b, mode, path)
				res := want
				if mode == "Uncached" {
					res, err = codegraph.NewService(state).Query(b.Context(), q)
				} else {
					res, err = execSlice(b.Context(), args)
				}
				if err != nil || len(res.Slices) != 1 || res.Slices[0].Body != want.Slices[0].Body {
					b.Fatalf("slice: %+v %v", res, err)
				}
			}
			b.StopTimer()
			raw, _ := json.Marshal(want)
			b.ReportMetric(float64(len(raw)), "output_bytes/op")
		})
	}
}

func prepareSliceIteration(b *testing.B, mode, path string) {
	b.Helper()
	if mode != "Cold" && mode != "Disk" {
		return
	}
	b.StopTimer()
	sliceWrites.Wait()
	clearSliceMemory()
	if mode == "Cold" {
		if err := os.Remove(path); err != nil {
			b.Fatal(err)
		}
	}
	b.StartTimer()
}
