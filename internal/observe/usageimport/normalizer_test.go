package usageimport_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/usageimport"
)

func TestNormalizerRegistry(t *testing.T) {
	seen := make(map[string]bool)
	for _, n := range usageimport.DefaultNormalizers() {
		if n.Name() == "" || seen[n.Name()] {
			t.Fatalf("duplicate or empty normalizer name %q", n.Name())
		}
		seen[n.Name()] = true
		if _, ok := usageimport.NormalizerByName(n.Name()); !ok {
			t.Fatalf("NormalizerByName(%q) returned false", n.Name())
		}
	}
	if _, ok := usageimport.NormalizerByName("nonexistent"); ok {
		t.Fatal("NormalizerByName(nonexistent) should be false")
	}
}

func TestSyncAllIncrementalWire(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "holds"), 0o700); err != nil {
		t.Fatalf("mkdir holds: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "holds", "h.jsonl"), []byte(`{"input":1}`+"\n"), 0o600); err != nil {
		t.Fatalf("write hold: %v", err)
	}
	logPath := filepath.Join(dir, "wire.jsonl")
	initial := "{\"id\":\"r1\",\"at\":\"2026-12-04T12:00:00Z\",\"provider\":\"p1\",\"model\":\"m1\",\"input_tokens\":100,\"output_tokens\":50,\"cost_usd\":0.01}\n" +
		"not-json\n" +
		"{\"id\":\"r2\",\"at\":\"2026-12-04T12:01:00Z\",\"billing\":\"subscription\",\"input_tokens\":200,\"output_tokens\":20,\"cost_usd\":0.05}\n"
	if err := os.WriteFile(logPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write wire log: %v", err)
	}

	ctx := context.Background()
	norms := []usageimport.Normalizer{&usageimport.WireNormalizer{RootDir: dir}}
	cursors := map[string]usageimport.Cursor{}
	var all []meter.UsageRow
	save := func(rows []meter.UsageRow, c usageimport.Cursor) error {
		cursors[c.Path] = c
		all = append(all, rows...)
		return nil
	}
	stats, err := usageimport.SyncAll(ctx, norms, func(p string) usageimport.Cursor { return cursors[p] }, save)
	if err != nil || stats.FilesScanned != 1 || stats.FilesUpdated != 1 || stats.RowsImported != 2 || stats.Skipped != 1 {
		t.Fatalf("first SyncAll = (%+v, %v)", stats, err)
	}
	if all[0].Spend.USDMicros != 10_000 || all[1].Spend.USDMicros != 0 || all[1].Spend.ShadowMicros != 50_000 {
		t.Fatalf("unexpected wire spend normalization: %+v, %+v", all[0].Spend, all[1].Spend)
	}
	// Second run with unchanged file and cursor does no work; appending one line imports only the delta.
	stats, err = usageimport.SyncAll(ctx, norms, func(p string) usageimport.Cursor { return cursors[p] }, save)
	if err != nil || stats.FilesUpdated != 0 || stats.RowsImported != 0 {
		t.Fatalf("repeat SyncAll = (%+v, %v), want no updates", stats, err)
	}
	extra := "{\"id\":\"r3\",\"at\":\"2026-12-04T12:02:00Z\",\"input_tokens\":10,\"output_tokens\":5}\n"
	if err := os.WriteFile(logPath, []byte(initial+extra), 0o600); err != nil {
		t.Fatalf("append wire log: %v", err)
	}
	stats, err = usageimport.SyncAll(ctx, norms, func(p string) usageimport.Cursor { return cursors[p] }, save)
	if err != nil || stats.RowsImported != 1 || len(all) != 3 {
		t.Fatalf("incremental SyncAll = (%+v, total=%d, err=%v)", stats, len(all), err)
	}
}
