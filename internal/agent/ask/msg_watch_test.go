package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
)

// lockedBuf is a bytes.Buffer the watcher goroutine writes and the test reads.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// waitSnapshots blocks until buf holds n NDJSON lines or five seconds pass.
func waitSnapshots(t *testing.T, buf *lockedBuf, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(buf.String(), "\n") < n {
		if time.Now().After(deadline) {
			t.Fatalf("want %d snapshots before the deadline, got:\n%s", n, buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStreamMsgWatchEmitsOnChange(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)

	if _, err := worktree.PostMsg("#all", "codex", "first", nil); err != nil {
		t.Fatalf("PostMsg 1: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var buf lockedBuf
	done := make(chan error, 1)
	go func() {
		done <- streamMsgWatch(ctx, &buf, "#all", "owner", helptext.JSON, 50, true, 10*time.Millisecond)
	}()

	waitSnapshots(t, &buf, 1)
	if _, err := worktree.PostMsg("#all", "gemini", "second", nil); err != nil {
		t.Fatalf("PostMsg 2: %v", err)
	}
	waitSnapshots(t, &buf, 2)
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
