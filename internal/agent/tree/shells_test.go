package tree

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanMainLateBackgroundedBashAcrossScans(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "main.jsonl")
	use := `{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"content":[{"type":"tool_use","id":"tuX","name":"Bash","input":{"command":"make slow"}}]}}` + "\n"
	res := `{"type":"user","timestamp":"2026-01-01T00:00:05Z","toolUseResult":{"backgroundTaskId":"bX"},"message":{"content":[{"type":"tool_result","tool_use_id":"tuX"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(use), 0o600); err != nil {
		t.Fatal(err)
	}
	c := loadScanCache()
	if n := len(c.scanMain(path).shells("p", "s")); n != 0 {
		t.Fatalf("shells before the result = %d", n)
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(res); err != nil {
		t.Fatal(err)
	}
	if err := fh.Close(); err != nil {
		t.Fatal(err)
	}
	got := c.scanMain(path).shells("p", "s")
	if len(got) != 1 || got[0].Command != "make slow" || got[0].ID != "bX" {
		t.Fatalf("shells = %+v", got)
	}
}

func TestAddMainBackgroundLaunchWhitespace(t *testing.T) {
	f := newFolder(&scanEntry{})
	for _, sp := range []string{"", " "} {
		f.addMain([]byte(`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"content":[{"type":"tool_use","id":"tu` +
			sp + `","name":"Bash","input":{"command":"sleep 1","run_in_background":` + sp + `true}}]}}`))
	}
	if n := len(f.e.Shells); n != 2 {
		t.Fatalf("shells = %d, want 2", n)
	}
}

func TestAddMainLateBackgroundedBash(t *testing.T) {
	f := newFolder(&scanEntry{})
	use := func(id, input string) {
		f.addMain([]byte(`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","message":{"content":[{"type":"tool_use","id":"` +
			id + `","name":"Bash","input":` + input + `}]}}`))
	}
	result := func(id, task string) {
		f.addMain([]byte(`{"type":"user","timestamp":"2026-01-01T00:00:05Z","toolUseResult":{"backgroundTaskId":"` + task +
			`"},"message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `"}]}}`))
	}
	use("tuA", `{"command":"sleep 1","run_in_background":true}`)
	result("tuA", "bA")
	use("tuB", `{"command":"make slow","description":"slow build"}`)
	result("tuB", "bB")
	got := f.e.shells("p", "s")
	if len(got) != 2 || got[0].Command != "sleep 1" || got[1].Command != "make slow" || got[1].Description != "slow build" || got[1].ID != "bB" {
		t.Fatalf("shells = %+v", got)
	}
}
