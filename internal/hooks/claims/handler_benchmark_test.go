package claims_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// benchPeerMessages approximates a busy coordination store whose messages are addressed to other agents.
const benchPeerMessages = 50

// benchClaims builds the module over a git checkout and a store holding messages for other agents only.
func benchClaims(b *testing.B) (event.HookHandler, string, string) {
	b.Helper()
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	repo := b.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		b.Fatalf("git init: %v (%s)", err, out)
	}
	state := b.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "dispatch"), 0o755); err != nil {
		b.Fatal(err)
	}
	store := coord.NewStore(state)
	for i := range benchPeerMessages {
		msg := subagents.Message{From: "claude", To: "@gemini", Type: subagents.MessageNote, Text: fmt.Sprintf("note %d", i)}
		if err := store.Send(msg); err != nil {
			b.Fatal(err)
		}
	}
	return claims.New(claims.Options{Store: store, StateDir: state, RepoRoot: repo, OwnerPID: os.Getpid(), Agent: "claude"}), repo, state
}

// benchPostTool runs one PostToolUse event per iteration after checking it stays a silent allow.
func benchPostTool(b *testing.B, in event.HookInput) {
	b.Helper()
	h, repo, _ := benchClaims(b)
	in.CWD = repo
	if dec, err := h.Handle(b.Context(), in); err != nil || dec.Action != event.ActionAllow {
		b.Fatalf("control decision = %+v, %v; want silent allow", dec, err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.Handle(b.Context(), in); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPostToolRead is the common PostToolUse: an inbox and stranded-run check with nothing to say.
func BenchmarkPostToolRead(b *testing.B) {
	benchPostTool(b, event.HookInput{Event: event.PostToolUse, ToolName: "Read", SessionID: "bench-session"})
}

// BenchmarkPostToolBash adds the lane-queue ref count that runs after every Bash call.
func BenchmarkPostToolBash(b *testing.B) {
	benchPostTool(b, event.HookInput{
		Event: event.PostToolUse, ToolName: "Bash", SessionID: "bench-session",
		ToolInput: map[string]any{"command": "git status"},
	})
}

// benchStrandedRecords approximates a dispatch folder after weeks of fan-outs, nearly all owned by other sessions.
const benchStrandedRecords = 5000

// BenchmarkPromptStranded is the UserPromptSubmit tail: a dispatch folder that changed since the last prompt's check,
// so the stranded scan reads this session's indexed records and stats nothing else.
func BenchmarkPromptStranded(b *testing.B) {
	h, repo, state := benchClaims(b)
	dir := filepath.Join(state, "dispatch")
	for i := range benchStrandedRecords {
		owner := "other-session"
		if i%500 == 0 {
			owner = "bench-session"
		}
		rec := subagents.Dispatch{ID: ids.DispatchID(fmt.Sprintf("d-%05d", i)), Owner: owner}
		raw, err := json.Marshal(rec)
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, string(rec.ID)+".json"), raw, 0o600); err != nil {
			b.Fatal(err)
		}
		if owner == "bench-session" {
			idx := filepath.Join(dir, subagents.OwnerIndexDir, owner+".ids")
			if err := fsx.AppendLine(idx, []byte(rec.ID), 0o600); err != nil {
				b.Fatal(err)
			}
		}
	}
	in := event.HookInput{Event: event.UserPromptSubmit, SessionID: "bench-session", CWD: repo}
	b.ReportAllocs()
	for b.Loop() {
		future := time.Now().Add(time.Second)
		if err := os.Chtimes(dir, future, future); err != nil {
			b.Fatal(err)
		}
		if _, err := h.Handle(b.Context(), in); err != nil {
			b.Fatal(err)
		}
	}
}
