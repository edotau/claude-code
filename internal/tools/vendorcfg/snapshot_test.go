package vendorcfg

import (
	"encoding/json"
	"os"
	"testing"
)

func TestClaudeSnapshotRemoteControlGuard(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	pathKeep, err := ClaudeSnapshotWith(nil, ClaudeSnapshotOptions{AvailableModels: []string{"claude-opus-5-5"}}, false)
	if err != nil {
		t.Fatalf("ClaudeSnapshotWith(keep): %v", err)
	}
	var docKeep map[string]any
	if raw, err := os.ReadFile(pathKeep); err != nil || json.Unmarshal(raw, &docKeep) != nil {
		t.Fatalf("read keep snapshot: err=%v", err)
	}
	if _, set := docKeep["remoteControlAtStartup"]; set {
		t.Fatalf("expected remoteControlAtStartup omitted when DisableRemoteControl=false, got %v", docKeep["remoteControlAtStartup"])
	}

	pathOff, err := ClaudeSnapshotWith(nil, ClaudeSnapshotOptions{DisableRemoteControl: true}, false)
	if err != nil {
		t.Fatalf("ClaudeSnapshotWith(off): %v", err)
	}
	var docOff map[string]any
	if raw, err := os.ReadFile(pathOff); err != nil || json.Unmarshal(raw, &docOff) != nil {
		t.Fatalf("read off snapshot: err=%v", err)
	}
	if got, ok := docOff["remoteControlAtStartup"].(bool); !ok || got {
		t.Fatalf("remoteControlAtStartup = %v (ok=%v), want false", docOff["remoteControlAtStartup"], ok)
	}

	pathLeaf, err := ClaudeSnapshot(nil, false)
	if err != nil {
		t.Fatalf("ClaudeSnapshot(leaf): %v", err)
	}
	if pathLeaf != pathOff {
		t.Fatalf("ClaudeSnapshot(leaf) path %q != DisableRemoteControl path %q", pathLeaf, pathOff)
	}

	pathOver, err := ClaudeSnapshotWith([]byte(`{"remoteControlAtStartup":true}`), ClaudeSnapshotOptions{DisableRemoteControl: true}, false)
	if err != nil {
		t.Fatalf("ClaudeSnapshotWith(override): %v", err)
	}
	var docOver map[string]any
	if raw, err := os.ReadFile(pathOver); err != nil || json.Unmarshal(raw, &docOver) != nil {
		t.Fatalf("read override snapshot: err=%v", err)
	}
	if got, ok := docOver["remoteControlAtStartup"].(bool); !ok || !got {
		t.Fatalf("caller override remoteControlAtStartup = %v (ok=%v), want true", docOver["remoteControlAtStartup"], ok)
	}
}
