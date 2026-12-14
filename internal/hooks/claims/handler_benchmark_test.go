package claims_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	"github.com/edotau/claude-code/internal/hooks/claims"
)

// benchPeerMessages approximates a busy coordination store whose messages are addressed to other agents.
const benchPeerMessages = 50

// benchClaims builds the module over a git checkout and a store holding messages for other agents only.
func benchClaims(b *testing.B) (event.HookHandler, string) {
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
	return claims.New(claims.Options{Store: store, StateDir: state, RepoRoot: repo, OwnerPID: os.Getpid(), Agent: "claude"}), repo
}

// benchPostTool runs one PostToolUse event per iteration after checking it stays a silent allow.
func benchPostTool(b *testing.B, in event.HookInput) {
	b.Helper()
	h, repo := benchClaims(b)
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
