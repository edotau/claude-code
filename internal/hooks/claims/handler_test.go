package claims_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/workflow/coord"
)

func TestClaimOverlapAndIsolation(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	target := filepath.Join(repo, "app.go")
	if err := os.WriteFile(target, []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	h := claims.New(claims.Options{Store: coord.NewStore(t.TempDir()), RepoRoot: repo, OwnerPID: os.Getpid()})
	if h.Name() != "claims" || len(h.Events()) != 3 {
		t.Fatalf("handler metadata = (%q, %d events), want (claims, 3)", h.Name(), len(h.Events()))
	}
	ctx := context.Background()

	// Non-edit tools and missing session IDs never error; missing session emits an advisory.
	dec, err := h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Read", ToolInput: map[string]any{"file_path": target}})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("Read decision = %+v, %v; want silent allow", dec, err)
	}
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Edit", ToolInput: map[string]any{"file_path": target}})
	if err != nil || dec.Action != event.ActionContext || dec.AdditionalContext == "" {
		t.Fatalf("missing session decision = %+v, %v; want context advisory", dec, err)
	}

	// Same-holder edits allow silently; a second session on the same canonical path triggers an overlap note.
	editA := event.HookInput{Event: event.PreToolUse, ToolName: "Edit", SessionID: "sess-a", ToolInput: map[string]any{"file_path": "app.go"}}
	for i := range 2 {
		dec, err = h.Handle(ctx, editA)
		if err != nil || dec.Action != event.ActionAllow {
			t.Fatalf("sess-a edit %d = %+v, %v; want allow", i+1, dec, err)
		}
	}
	editB := event.HookInput{
		Event: event.PreToolUse, ToolName: "Write", SessionID: "sess-b",
		ToolInput: map[string]any{"file_path": target}, AgentID: "worker-1",
	}
	dec, err = h.Handle(ctx, editB)
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "sess-a") {
		t.Fatalf("sess-b overlap = %+v, %v; want context mentioning sess-a", dec, err)
	}
}

func TestOwnerErrorAndCanceledContext(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	h := claims.New(claims.Options{Store: coord.NewStore(t.TempDir()), RepoRoot: repo, OwnerPID: 1})
	in := event.HookInput{Event: event.PreToolUse, ToolName: "Edit", SessionID: "sess-a", ToolInput: map[string]any{"file_path": filepath.Join(repo, "a.go")}}

	dec, err := h.Handle(context.Background(), in)
	if err != nil || dec.Action != event.ActionContext || dec.AdditionalContext == "" {
		t.Fatalf("invalid owner PID decision = %+v, %v; want advisory context", dec, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dec, err = h.Handle(ctx, in)
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("canceled context decision = %+v, %v; want silent allow", dec, err)
	}
}

func TestPeerMessagesInjectedOnceOnHookEvents(t *testing.T) {
	store := coord.NewStore(t.TempDir())
	longBody := strings.Repeat("word ", 25) + "END_MARKER"
	if err := store.Send(subagents.Message{From: "gemini", To: "@claude", Type: subagents.MessageNote, Text: longBody}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	h := claims.New(claims.Options{Store: store, RepoRoot: t.TempDir(), OwnerPID: os.Getpid(), Agent: "claude"})
	dec, err := h.Handle(context.Background(), event.HookInput{Event: event.PostToolUse, ToolName: "Read"})
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "END_MARKER") {
		t.Fatalf("PostToolUse inbox = (%+v, %v), want full peer message", dec, err)
	}
	// Cursor advanced: a second hook call must not re-inject the same message.
	again, err := h.Handle(context.Background(), event.HookInput{Event: event.PostToolUse, ToolName: "Read"})
	if err != nil || again.Action != event.ActionAllow || again.AdditionalContext != "" {
		t.Fatalf("second PostToolUse = (%+v, %v), want silent allow", again, err)
	}
}

func TestGeminiPeerMessagesInjectedOnPromptSkippedOnPostTool(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	store := coord.NewStore(t.TempDir())
	if err := store.Send(subagents.Message{From: "claude", To: "@gemini", Type: subagents.MessageNote, Text: "ping from claude"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	h := claims.New(claims.Options{Store: store, RepoRoot: repo, OwnerPID: os.Getpid(), Agent: "gemini"})
	ctx := context.Background()

	// PostToolUse on gemini drops AdditionalContext, so inbox must not be consumed there.
	post, err := h.Handle(ctx, event.HookInput{Event: event.PostToolUse, ToolName: "Read"})
	if err != nil || post.Action != event.ActionAllow || post.AdditionalContext != "" {
		t.Fatalf("gemini PostToolUse = (%+v, %v), want silent allow", post, err)
	}
	prompt, err := h.Handle(ctx, event.HookInput{Event: event.UserPromptSubmit})
	if err != nil || prompt.Action != event.ActionContext || !strings.Contains(prompt.AdditionalContext, "ping from claude") {
		t.Fatalf("gemini UserPromptSubmit = (%+v, %v), want peer message", prompt, err)
	}
	again, err := h.Handle(ctx, event.HookInput{Event: event.UserPromptSubmit})
	if err != nil || again.Action != event.ActionAllow || again.AdditionalContext != "" {
		t.Fatalf("second gemini UserPromptSubmit = (%+v, %v), want silent allow", again, err)
	}
}
