package tree

import (
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

func TestMinimalPaletteStylesTreeAndDashboardWithoutDim(t *testing.T) {
	now := time.Now()
	ds := []Dispatch{
		{ID: "20261130T175715.873-codex", Agent: "codex", Model: "gpt-6-astra", Provider: "databricks", launch: "dev",
			Status: statusRunning, Duration: "2m", Repo: "/tmp/worktrees/claude/feat", Live: "4 tools · bash: go test"},
		{ID: "20261130T174209.000-gemini", Agent: "gemini", Model: "gemini-4-argon", Provider: "google",
			Status: statusLost, Duration: "9m", Repo: "/tmp/repo"},
	}
	var b strings.Builder
	renderTree(&b, &Tree{Dispatches: ds}, now, 120, "\x1b[32m")
	out := b.String()
	if strings.Contains(out, ansi.Dim) {
		t.Errorf("painted tree used hard-to-read SGR dim:\n%q", out)
	}
	if !strings.Contains(out, "\x1b[") || !strings.Contains(out, "[wt/feat]") {
		t.Errorf("painted tree missing ANSI styling or repo tag:\n%q", out)
	}
	for line := range strings.SplitSeq(strings.TrimRight(out, "\n"), "\n") {
		if n := textutil.DisplayWidth(stripEsc(line)); n > 120 {
			t.Errorf("painted line wider than 120 (%d): %q", n, stripEsc(line))
		}
	}
	nodes := Build(nil, ds)
	lines := dashLines(dashState{width: 100, height: 20}, nodes, now, "\x1b[32m")
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, ansi.Dim) || strings.Contains(joined, "\x1b[7m") {
		t.Errorf("painted dashboard used SGR dim or harsh reverse video:\n%q", joined)
	}
}

func TestPaintPaneLinesStylesEventsAndKeepsPlainUnchanged(t *testing.T) {
	raw := []string{"agent  codex", "──────────", "▸ bash ls", "✓ bash ok", "✗ bash fail", "∴ thinking", "live · esc/q back"}
	if got := paintPaneLines(raw, 2, 40, ""); strings.Join(got, "\n") != strings.Join(raw, "\n") {
		t.Errorf("plain paintPaneLines modified lines: %q", got)
	}
	painted := paintPaneLines(raw, 2, 40, "\x1b[32m")
	for i, line := range painted {
		if !strings.Contains(line, "\x1b[") || stripEsc(line) != raw[i] {
			t.Errorf("line %d: got %q (stripped %q), want styled %q", i, line, stripEsc(line), raw[i])
		}
	}
}
