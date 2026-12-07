package remember

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/servers"
)

func TestWriteOutsideMemoryTriggersBackgroundGraphSync(t *testing.T) {
	var gotRoot string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != graphSyncPath || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Root string `json:"root"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotRoot = req.Root
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	stateDir := t.TempDir()
	rt := servers.ServerRuntime{
		Schema:    1,
		Endpoints: []servers.Endpoint{{Link: servers.LinkLoopback, Addr: strings.TrimPrefix(srv.URL, "http://")}},
	}
	raw, _ := json.Marshal(rt)
	if err := os.WriteFile(filepath.Join(stateDir, proxyStateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	h := New(Options{StateDir: stateDir, MemoryDir: filepath.Join(t.TempDir(), "memory")})
	in := event.HookInput{
		Event:     event.PostToolUse,
		ToolName:  "Edit",
		CWD:       repo,
		ToolInput: map[string]any{"file_path": filepath.Join(repo, "main.go")},
	}
	if _, err := h.Handle(context.Background(), in); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if gotRoot == "" {
		t.Fatal("expected PostToolUse code write to trigger /_graph/sync")
	}
}
