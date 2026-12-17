package ctxstore

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
)

func BenchmarkContextReference(b *testing.B) {
	for _, mode := range []string{"Index", "ReferenceCold", "ReferenceWarm"} {
		b.Run(mode, func(b *testing.B) {
			s := referenceStore(b, filepath.Join(b.TempDir(), "context.db"), b.TempDir())
			req := memo.CtxIndexRequest{Kind: "execution", Path: "exec:bench", Label: "output", SessionID: "bench",
				Content: strings.Repeat("needle context line with repeatable content\n", 200)}
			index := s.Index
			if mode != "Index" {
				index = s.IndexReference
			}
			seed, err := index(b.Context(), req)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if mode == "ReferenceCold" {
					b.StopTimer()
					if _, err := s.db.Exec(`DELETE FROM chunks_doc`); err != nil {
						b.Fatal(err)
					}
					if _, err := s.db.Exec(`DELETE FROM sources`); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
				res, err := index(b.Context(), req)
				if err != nil || res.BytesTotal != seed.BytesTotal || res.ChunkCount != seed.ChunkCount {
					b.Fatalf("index: %+v %v", res, err)
				}
			}
		})
	}
}

func BenchmarkContextDelta(b *testing.B) {
	for _, delta := range []bool{false, true} {
		name := "Full"
		if delta {
			name = "Delta"
		}
		b.Run(name, func(b *testing.B) {
			s := referenceStore(b, filepath.Join(b.TempDir(), "context.db"), b.TempDir())
			_, err := s.Index(b.Context(), memo.CtxIndexRequest{Path: "exec:bench", SessionID: "bench",
				Content: strings.Repeat("needle context line\n", 80)})
			if err != nil {
				b.Fatal(err)
			}
			req := memo.CtxSearchRequest{Paths: []string{"exec:bench"}, Queries: []string{"needle"}, SessionID: "bench"}
			searchReference(b, s, req, delta)
			b.ReportAllocs()
			b.ResetTimer()
			var res memo.CtxSearchResult
			for b.Loop() {
				res = searchReference(b, s, req, delta)
			}
			b.StopTimer()
			raw, err := json.Marshal(res)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(len(raw)), "output_bytes/op")
		})
	}
}
