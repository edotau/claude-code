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

func TestTranscriptNormalizersParseAndReplay(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	claudePath := filepath.Join(dir, "claude.jsonl")
	claudeData := "{\"timestamp\":\"2026-12-04T12:00:00Z\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\",\"model\":\"c-model\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}}\n" +
		"{\"timestamp\":\"2026-12-04T12:00:01Z\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\",\"model\":\"c-model\",\"usage\":{\"input_tokens\":10,\"output_tokens\":80}}}\n" +
		"{\"timestamp\":\"2026-12-04T12:00:02Z\",\"message\":{\"id\":\"m2\",\"role\":\"assistant\",\"model\":\"<synthetic>\",\"usage\":{\"input_tokens\":5,\"output_tokens\":5}}}\n"
	if err := os.WriteFile(claudePath, []byte(claudeData), 0o600); err != nil {
		t.Fatalf("write claude log: %v", err)
	}
	cRes, err := usageimport.NewClaudeNormalizer().ParseFile(ctx, claudePath, 0)
	if err != nil || len(cRes.Rows) != 1 || cRes.Rows[0].Usage.OutputTokens != 80 {
		t.Fatalf("Claude ParseFile = (%+v, %v), want 1 deduped row with output=80", cRes.Rows, err)
	}

	codexPath := filepath.Join(dir, "codex.jsonl")
	line1 := "{\"timestamp\":\"2026-12-04T12:00:00Z\",\"model\":\"gpt-x\",\"info\":{\"total_token_usage\":{\"input_tokens\":100,\"cached_input_tokens\":20,\"output_tokens\":40}}}\n"
	line2 := "{\"timestamp\":\"2026-12-04T12:01:00Z\",\"info\":{\"total_token_usage\":{\"input_tokens\":250,\"cached_input_tokens\":50,\"output_tokens\":90}}}\n"
	if err := os.WriteFile(codexPath, []byte(line1+line2), 0o600); err != nil {
		t.Fatalf("write codex log: %v", err)
	}
	// Starting at len(line1) replays line1 for model and prior totals, emitting only line2's delta.
	xRes, err := usageimport.NewCodexNormalizer().ParseFile(ctx, codexPath, int64(len(line1)))
	if err != nil || len(xRes.Rows) != 1 {
		t.Fatalf("Codex ParseFile = (%+v, %v), want 1 delta row", xRes.Rows, err)
	}
	if xRes.Rows[0].Model != "gpt-x" || xRes.Rows[0].Usage.InputTokens != 120 || xRes.Rows[0].Usage.CacheReadTokens != 30 || xRes.Rows[0].Usage.OutputTokens != 50 {
		t.Fatalf("unexpected Codex delta row: %+v", xRes.Rows[0])
	}

	geminiPath := filepath.Join(dir, "session.json")
	geminiData := `{"sessionId":"s1","model":"gem-x","messages":[{"id":"g1","timestamp":"2026-12-04T12:00:00Z","usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":30,"candidatesTokenCount":40,"thoughtsTokenCount":10}}]}`
	if err := os.WriteFile(geminiPath, []byte(geminiData), 0o600); err != nil {
		t.Fatalf("write gemini session: %v", err)
	}
	gRes, err := usageimport.NewGeminiNormalizer().ParseFile(ctx, geminiPath, 0)
	if err != nil || len(gRes.Rows) != 1 {
		t.Fatalf("Gemini ParseFile = (%+v, %v), want 1 row", gRes.Rows, err)
	}
	u := gRes.Rows[0].Usage
	if u.InputTokens != 70 || u.CacheReadTokens != 30 || u.OutputTokens != 50 || u.ReasoningTokens != 10 {
		t.Fatalf("unexpected Gemini usage: %+v", u)
	}
}
