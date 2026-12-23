package tree

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const benchRecords = 2000

func benchDispatchDir(b *testing.B) string {
	b.Helper()
	dir, settled := b.TempDir(), time.Now().Add(-time.Hour)
	for i := range benchRecords {
		id := fmt.Sprintf("20260101T000000.%04d-claude", i)
		raw := fmt.Sprintf(`{"id":%q,"status":"ok","time":"2026-01-01T00:00:00Z"}`, id)
		path := filepath.Join(dir, id+".json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.Chtimes(path, settled, settled); err != nil {
			b.Fatal(err)
		}
	}
	return dir
}

func BenchmarkFindOneRecord(b *testing.B) {
	const id = "20260101T000000.1000-claude"
	dir := benchDispatchDir(b)
	b.Run("all", func(b *testing.B) {
		r := NewReader(dir)
		r.Read()
		r.Read()
		b.ResetTimer()
		for b.Loop() {
			if got := r.Read(); len(got.Records) != benchRecords {
				b.Fatalf("read %d records", len(got.Records))
			}
		}
	})
	b.Run("by-id", func(b *testing.B) {
		r := NewReader(dir)
		for b.Loop() {
			if got := r.ReadIDs([]string{id}); len(got.Records) != 1 || got.Records[0].Dispatch == nil {
				b.Fatalf("read %+v", got)
			}
		}
	})
}
