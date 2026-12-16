package tree

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

func writeDispatchFile(t *testing.T, dir string, d subagents.Dispatch) string {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal dispatch: %v", err)
	}
	path := filepath.Join(dir, string(d.ID)+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write dispatch: %v", err)
	}
	return path
}

func TestReaderCachingAndMalformedFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	d1 := subagents.Dispatch{ID: "20261204T120000.000-claude", Status: status.DispatchOK, Time: now}
	writeDispatchFile(t, dir, d1)
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mismatch.json"), []byte(`{"id":"other","status":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	settled := time.Now().Add(-time.Hour)
	for _, name := range []string{string(d1.ID) + ".json", "bad.json", "mismatch.json"} {
		if err := os.Chtimes(filepath.Join(dir, name), settled, settled); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(dir)
	first := r.Read()
	if first.Loaded != 3 || first.Cached != 0 || len(first.Records) != 3 {
		t.Fatalf("first Read = (loaded=%d cached=%d records=%d), want 3/0/3", first.Loaded, first.Cached, len(first.Records))
	}
	second := r.Read()
	if second.Loaded != 0 || second.Cached != 3 {
		t.Fatalf("second Read = (loaded=%d cached=%d), want 0/3 cache hits", second.Loaded, second.Cached)
	}
}
