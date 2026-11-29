//go:build unix

package agent

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// A FIFO at a session brief path is refused without blocking on an open with no writer.
func TestReadOwnBriefRefusesFIFO(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	path, err := WriteBrief(SessionBriefName("codex", "s"), "real")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip("mkfifo unavailable:", err)
	}
	done := make(chan bool, 1)
	go func() { _, ok := ReadOwnBrief(path, "s"); done <- ok }()
	select {
	case ok := <-done:
		if ok {
			t.Error("FIFO brief read")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadOwnBrief blocked on a FIFO")
	}
}
