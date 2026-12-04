package tree

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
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

func TestBuildHierarchyCyclesAndFormat(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 10, 0, time.UTC)
	runA := ids.RunID("20261204T120000.000-plan")
	root := &subagents.Dispatch{
		ID: "20261204T120000.000-claude", Status: status.DispatchRunning, Time: now.Add(-2 * time.Second),
		Trace: subagents.Trace{Run: runA},
		Route: route.Resolved{Agent: route.AgentClaude, Model: "bad\nmodel", Provider: route.ProviderAnthropic, Profile: "p1"},
	}
	child := &subagents.Dispatch{
		ID: "20261204T120001.000-codex", Status: status.DispatchOK, Time: now, DurationMS: 500,
		Trace: subagents.Trace{Run: runA, Parent: root.ID},
	}
	cyc1 := &subagents.Dispatch{ID: "20261204T120002.000-a", Status: status.DispatchOK, Trace: subagents.Trace{Parent: "20261204T120003.000-b"}}
	cyc2 := &subagents.Dispatch{ID: "20261204T120003.000-b", Status: status.DispatchOK, Trace: subagents.Trace{Parent: cyc1.ID}}
	tr := Build(ReadResult{Records: []Record{
		{File: "root.json", Dispatch: root}, {File: "child.json", Dispatch: child},
		{File: "c1.json", Dispatch: cyc1}, {File: "c2.json", Dispatch: cyc2},
	}})
	if len(tr.Groups) != 2 || len(tr.Issues) == 0 {
		t.Fatalf("Build = (%d groups, %d issues), want 2 groups and cycle issue", len(tr.Groups), len(tr.Issues))
	}
	if len(tr.Groups[0].Roots) == 0 {
		t.Fatalf("expected root in first group: %+v", tr.Groups)
	}
	text := FormatText(tr, now)
	if !strings.Contains(text, "bad_model") || !strings.Contains(text, "2s") {
		t.Fatalf("FormatText did not sanitize model or compute running duration:\n%s", text)
	}
}

func TestReaperMarksDeadRunningLost(t *testing.T) {
	dir := t.TempDir()
	deadID := ids.DispatchID("20261204T120200.000-claude")
	// Preserve extra fields while transitioning a running record with a stale PID start token to lost.
	deadRaw := `{"id":"20261204T120200.000-claude","status":"running","pid":` +
		jsonInt(os.Getpid()) + `,"pid_start":"stale-start-token-mismatch","extra_field":"keep"}`
	deadPath := filepath.Join(dir, string(deadID)+".json")
	if err := os.WriteFile(deadPath, []byte(deadRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	writeDispatchFile(t, dir, subagents.Dispatch{ID: "20261204T120201.000-codex", Status: status.DispatchOK})
	writeDispatchFile(t, dir, subagents.Dispatch{ID: "20261204T120202.000-gemini", Status: status.DispatchRunning})

	res := NewReaper(dir).Reap()
	if len(res.Changed) != 1 || res.Changed[0].ID != deadID || res.Changed[0].To != status.DispatchLost {
		t.Fatalf("Reap changed = %+v, want only %s -> lost", res.Changed, deadID)
	}
	if len(res.Issues) != 1 {
		t.Fatalf("Reap issues = %+v, want 1 issue for incomplete PID", res.Issues)
	}
	updated, err := os.ReadFile(deadPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), `"lost"`) || !strings.Contains(string(updated), `"keep"`) {
		t.Fatalf("reaped file = %s, want lost status and preserved extra_field", updated)
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
