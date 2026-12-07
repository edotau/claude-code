package tree

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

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
