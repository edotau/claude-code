package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/verb"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestDispatchStreamReportsWriteFailure: a stream whose output cannot be written must not end as a clean run.
func TestDispatchStreamReportsWriteFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	preview := dispatchPreview{Plan: route.RoutePlan{Hops: []route.Hop{{Route: route.Resolved{Agent: route.AgentClaude}}}}}
	df := dispatchFlags{}
	df.rf.Format = dispatchStream
	finish := startDispatchStream(context.Background(), verb.IO{Out: failingWriter{}, Err: failingWriter{}}, &df, preview)
	if df.dispatchID == "" {
		t.Fatal("stream did not fix the dispatch id before the run")
	}
	if err := finish(dispatchexec.Result{}); err == nil {
		t.Error("finish returned nil after every write failed")
	}
	df.rf.Format = "json"
	if err := startDispatchStream(context.Background(), verb.IO{Out: failingWriter{}, Err: failingWriter{}}, &df, preview)(dispatchexec.Result{}); err != nil {
		t.Errorf("a non-stream format wrote to the stream: %v", err)
	}
}

func TestAgentsResultAndTailReadAnswerFromRecord(t *testing.T) {
	dir := t.TempDir()
	id := ids.DispatchID("20261207T224900.000-claude")
	rec := subagents.Dispatch{
		Schema: dispatchexec.RecordSchema, ID: id, Status: status.DispatchOK,
		Route: route.Resolved{Agent: route.AgentClaude, Model: "sonnet"}, Answer: "record-only answer",
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, string(id)+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := runAgentsResult(context.Background(), []string{"--dir", dir, string(id)}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || !strings.Contains(out.String(), "record-only answer") {
		t.Fatalf("result code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = runAgentsTail(context.Background(), []string{"--dir", dir, string(id)}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || !strings.Contains(out.String(), "record-only answer") || !strings.Contains(out.String(), "[done] ok") {
		t.Fatalf("tail fallback code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// Truncated answer falls back to .events.jsonl for the full output.
	rec.Answer = "trunc"
	rec.AnswerTruncated = true
	raw, _ = json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, string(id)+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	evLine := `{"schema":1,"trace":{"dispatch":"` + string(id) + `"},"kind":"text","text":"full-streamed-answer"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, string(id)+".events.jsonl"), []byte(evLine), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code = runAgentsResult(context.Background(), []string{"--dir", dir, string(id)}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || !strings.Contains(out.String(), "full-streamed-answer") {
		t.Fatalf("truncated result code=%d out=%q", code, out.String())
	}
}

func TestResolveDispatchTaskWithShellContexts(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	ctxDir := filepath.Join(cfgDir, "contexts")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pack := "vars:\n  greeting: printf hello-pack\ntemplate: |\n  val={{.greeting}}\n"
	if err := os.WriteFile(filepath.Join(ctxDir, "demo.yaml"), []byte(pack), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(cfgDir, "brief.yaml")
	brief := "goal: check context\nowns: [a.go]\ndone_check: go test\nshell_contexts: [demo]\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	df := dispatchFlags{briefs: briefFlag{briefPath}, contexts: briefFlag{"demo,missing"}, workdir: cfgDir}
	df.rf.Format = "text"
	var errBuf bytes.Buffer
	if code := resolveDispatchTask(&df, nil, verb.IO{Err: &errBuf}); code != -1 {
		t.Fatalf("resolveDispatchTask code = %d, err = %s", code, errBuf.String())
	}
	if !strings.Contains(df.rf.Task, `<shell-context name="demo">`) || !strings.Contains(df.rf.Task, "val=hello-pack") {
		t.Fatalf("task missing rendered context: %q", df.rf.Task)
	}
	if !strings.Contains(errBuf.String(), `unknown pack "missing"`) {
		t.Fatalf("expected non-blocking missing pack notice, got %q", errBuf.String())
	}
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAgentsMsgFollowStreamsNewMessages(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, errBuf := &syncBuf{}, &syncBuf{}
	done := make(chan int, 1)
	go func() {
		done <- runCoordMsg(ctx, []string{"--from", "gemini", "--follow", "--poll", "10ms"}, verb.IO{Out: out, Err: errBuf})
	}()
	sendCode := runCoordMsg(context.Background(), []string{"@gemini", "ping-live", "--from", "claude"}, verb.IO{Out: &bytes.Buffer{}, Err: errBuf})
	if sendCode != verb.ExitOK {
		t.Fatalf("send code = %d, err = %s", sendCode, errBuf.String())
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "ping-live") {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != verb.ExitOK {
		t.Fatalf("follow code = %d, err = %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "ping-live") {
		t.Fatalf("follow output = %q, want ping-live", out.String())
	}
}
