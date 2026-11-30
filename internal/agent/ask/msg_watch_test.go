package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
)

func TestStreamMsgWatchEmitsOnChange(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	if _, err := worktree.PostMsg("#all", "codex", "first", nil); err != nil {
		t.Fatalf("PostMsg 1: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- streamMsgWatch(ctx, &buf, "#all", "owner", helptext.JSON, 50, true, 50*time.Millisecond)
	}()

	time.Sleep(90 * time.Millisecond)
	if _, err := worktree.PostMsg("#all", "gemini", "second", nil); err != nil {
		t.Fatalf("PostMsg 2: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("streamMsgWatch: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("want >=2 NDJSON snapshots, got %d:\n%s", len(lines), buf.String())
	}
	var last WatchEvent
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("unmarshal last event: %v", err)
	}
	if last.Type != "snapshot" || last.History == nil || len(last.History.Messages) != 2 {
		t.Fatalf("last event = %+v, want 2 messages in #all", last)
	}
	if last.History.Messages[1].Text != "second" {
		t.Fatalf("last message text = %q, want second", last.History.Messages[1].Text)
	}
}
