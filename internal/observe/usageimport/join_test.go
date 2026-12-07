package usageimport

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
)

func TestClaudeNormalizerJoinsDispatchFromSessionIndex(t *testing.T) {
	dir := t.TempDir()
	idxPath := filepath.Join(dir, "sessions.jsonl")
	wantDispatch := ids.DispatchID("20261207T120000.000-claude")
	idxLine := `{"session":"sess-join-1","dispatch":"` + string(wantDispatch) + `","try":2}` + "\n"
	if err := os.WriteFile(idxPath, []byte(idxLine), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(dir, "sess-join-1.jsonl")
	line := `{"type":"assistant","uuid":"u1","sessionId":"sess-join-1","timestamp":"2026-12-07T12:00:00Z","message":{"id":"m1","role":"assistant","model":"claude-sonnet-5-5","usage":{"input_tokens":10,"output_tokens":20}}}` + "\n"
	if err := os.WriteFile(transcript, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	n := &ClaudeNormalizer{SessionIndexPath: idxPath}
	res, err := n.ParseFile(context.Background(), transcript, 0)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(res.Rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(res.Rows))
	}
	if res.Rows[0].Dispatch != wantDispatch || res.Rows[0].Try != 2 {
		t.Fatalf("got dispatch=%q try=%d, want %q try=2", res.Rows[0].Dispatch, res.Rows[0].Try, wantDispatch)
	}
}
