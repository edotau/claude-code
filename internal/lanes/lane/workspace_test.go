package lane

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type parsedWorkspace struct {
	Folders  []workspaceFolder `json:"folders"`
	Settings map[string]any    `json:"settings"`
}

func readWorkspaceDoc(t *testing.T, wsPath string) parsedWorkspace {
	t.Helper()
	gotRaw, err := os.ReadFile(wsPath)
	if err != nil {
		t.Fatalf("read workspace: %v", err)
	}
	var got parsedWorkspace
	if err := json.Unmarshal(gotRaw, &got); err != nil {
		t.Fatalf("unmarshal workspace: %v", err)
	}
	return got
}

func seedWorkspaceFile(t *testing.T, lanesRoot, extraDir string) string {
	t.Helper()
	if err := os.MkdirAll(lanesRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	wsPath := WorkspacePath(lanesRoot)
	doc := map[string]any{
		"folders": []map[string]string{
			{"name": "stale", "path": filepath.Join(lanesRoot, "gone-lane")},
			{"name": "notes", "path": extraDir},
		},
		"settings": map[string]any{"files.autoSave": "afterDelay"},
	}
	raw, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(wsPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return wsPath
}

func TestSyncWorkspacePreservesSettingsAndCustomFolders(t *testing.T) {
	mainDir, _ := initTestRepo(t)
	s, err := OpenStore(mainDir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	s.LanesRoot = filepath.Join(t.TempDir(), "myrepo")
	extraDir := filepath.Join(t.TempDir(), "notes")
	wsPath := seedWorkspaceFile(t, s.LanesRoot, extraDir)

	ctx := context.Background()
	meta, err := s.Create(ctx, CreateOptions{Name: "alpha", SyncSeed: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got := readWorkspaceDoc(t, wsPath)
	if got.Settings["files.autoSave"] != "afterDelay" {
		t.Fatalf("settings lost: %+v", got.Settings)
	}
	wantPaths := []string{s.MainDir, meta.Path, extraDir}
	if len(got.Folders) != len(wantPaths) {
		t.Fatalf("folders = %+v, want %d", got.Folders, len(wantPaths))
	}
	for i, wp := range wantPaths {
		if got.Folders[i].Path != wp {
			t.Fatalf("folder[%d] = %q, want %q", i, got.Folders[i].Path, wp)
		}
	}
	if _, changed, err := s.SyncWorkspace(ctx); err != nil || changed {
		t.Fatalf("second SyncWorkspace = (changed=%v, err=%v), want (false, nil)", changed, err)
	}
}

func TestRenderWorkspacePreservesJSONCAndURIFolders(t *testing.T) {
	mainDir := filepath.Join(t.TempDir(), "repo")
	lanesRoot := filepath.Join(t.TempDir(), "lanes")
	src := []byte(`{
		// keep comment-bearing JSONC
		"folders": [
			{"name": "stale-rel", "path": "gone-lane"},
			{"name": "remote", "uri": "vscode-remote://ssh-remote+box/src", "extra": true},
		],
		"settings": {"editor.tabSize": 4},
	}`)
	out, err := renderWorkspace(src, mainDir, lanesRoot, []Meta{{Name: "alpha", Path: filepath.Join(lanesRoot, "alpha")}})
	if err != nil {
		t.Fatalf("renderWorkspace: %v", err)
	}
	var doc struct {
		Folders  []map[string]any `json:"folders"`
		Settings map[string]any   `json:"settings"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(doc.Folders) != 3 || doc.Folders[2]["uri"] != "vscode-remote://ssh-remote+box/src" || doc.Folders[2]["extra"] != true {
		t.Fatalf("URI folder not preserved: %+v", doc.Folders)
	}
	if _, err := renderWorkspace([]byte("null\n"), mainDir, lanesRoot, nil); err == nil {
		t.Fatal("expected error for null workspace document")
	}
}
