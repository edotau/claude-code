package memory

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

func TestOpencodeExportRejectsOutputOverCap(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	old := exportMaxBytes
	exportMaxBytes = 64 << 10
	t.Cleanup(func() { exportMaxBytes = old })
	dir := t.TempDir()
	script := "#!/bin/sh\nhead -c " + strconv.FormatInt(exportMaxBytes+4096, 10) + " /dev/zero\n"
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if data, err := opencodeExport("ses_1", dir); err == nil {
		t.Fatalf("export over %d bytes accepted (%d bytes)", exportMaxBytes, len(data))
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte("#!/bin/sh\nprintf '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if data, err := opencodeExport("ses_1", dir); err != nil || string(data) != "{}" {
		t.Fatalf("small export = %q, %v; want {}", data, err)
	}
}

func TestLoadOpencodeExportRealBytes(t *testing.T) {
	data, err := os.ReadFile("testdata/opencode-export.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := loadOpencodeExport(data)
	if err != nil {
		t.Fatal(err)
	}
	// write + edit on one file; the read and the patch parts are not edits
	if got.Edits != 2 || got.FinalText != "DONE" {
		t.Fatalf("got %+v", got)
	}
	if len(got.EditedPaths) != 1 || !strings.HasSuffix(got.EditedPaths[0], "/note.txt") {
		t.Fatalf("paths %v", got.EditedPaths)
	}
}

func TestLoadCopilotEvents(t *testing.T) {
	got := loadCopilotEvents([]copilotEvent{
		{typ: "tool.execution_start", toolName: "edit", arguments: map[string]any{"path": "/a"}},
		{typ: "tool.execution_start", toolName: "view", arguments: map[string]any{"path": "/b"}},
		{typ: "tool.execution_start", toolName: "create", arguments: map[string]any{"path": "/a"}},
		{typ: "assistant.message", content: "first"},
		{typ: "assistant.message", content: "last"},
	})
	want := agentTranscript{Edits: 2, EditedPaths: []string{"/a"}, FinalText: "last"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestLoadOpencodeExportFilters(t *testing.T) {
	doc := `{"info":{"id":"ses_x"},"messages":[
	{"info":{"role":"user"},"parts":[{"type":"text","text":"ask"},{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"/u"}}}]},
	{"info":{"role":"assistant"},"parts":[
	{"type":"tool","tool":"edit","state":{"status":"error","input":{"filePath":"/failed"}}},
	{"type":"tool","tool":"write","state":{"status":"completed","input":{"filePath":"/z"}}},
	{"type":"tool","tool":"edit","state":{"status":"completed","input":{"filePath":"/a"}}},
	{"type":"text","text":"bye"}]}]}`
	got, err := loadOpencodeExport([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := agentTranscript{Edits: 2, EditedPaths: []string{"/a", "/z"}, FinalText: "bye"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}
