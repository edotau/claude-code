package tree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFillStepsWindow(t *testing.T) {
	var b strings.Builder
	for i := range 250 {
		fmt.Fprintf(&b, `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%d","name":"Bash","input":{}}]}}`+"\n", i)
	}
	// results for an evicted step and a kept step
	b.WriteString(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t3","is_error":true}]}}` + "\n")
	b.WriteString(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t249","is_error":true}]}}` + "\n")
	path := filepath.Join(t.TempDir(), "a.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := Subagent{Transcript: path}
	fillSteps(&sub)
	if len(sub.Steps) != 100 || sub.Steps[0].Seq != 150 || sub.Steps[99].Seq != 249 {
		t.Fatalf("window = %d steps, seq %d..%d", len(sub.Steps), sub.Steps[0].Seq, sub.Steps[len(sub.Steps)-1].Seq)
	}
	for _, s := range sub.Steps[:99] {
		if s.Error {
			t.Fatalf("seq %d flagged by an evicted result", s.Seq)
		}
	}
	if !sub.Steps[99].Error {
		t.Fatal("kept tool_use not flagged")
	}
}
