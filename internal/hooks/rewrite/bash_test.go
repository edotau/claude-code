package rewrite_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
)

func TestRewriteLineWrapKeepAndStrip(t *testing.T) {
	if out := rewrite.DecideLine("git status", false); out.Verdict != shellwrap.VerdictWrapped {
		t.Fatalf("DecideLine(git status) verdict = %q, want %q", out.Verdict, shellwrap.VerdictWrapped)
	}
	got, note, ok := rewrite.RewriteLine("git status", false)
	if !ok || got != "rtk git status" || note == "" {
		t.Fatalf("RewriteLine(git status, false) = (%q, %q, %v); want wrapped with note", got, note, ok)
	}
	got, note, ok = rewrite.RewriteLine("git commit -m msg", false)
	if ok || got != "git commit -m msg" || note != "" {
		t.Fatalf("RewriteLine(git commit, false) = (%q, %q, %v); want untouched keep", got, note, ok)
	}
	got, note, ok = rewrite.RewriteLine("rtk git status", true)
	if !ok || got != "git status" || note == "" {
		t.Fatalf("RewriteLine(rtk git status, true) = (%q, %q, %v); want stripped under CODEMODE", got, note, ok)
	}
}

func TestHandleBashAndCodeModePrecedence(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	t.Setenv("CODEMODE", "")
	h := rewrite.New(rewrite.Options{StateDir: tmp})
	if h.Name() != rewrite.ModuleName || len(h.Events()) != 1 || h.Events()[0] != event.PreToolUse {
		t.Fatalf("handler metadata = (%q, %v), want (%q, [PreToolUse])", h.Name(), h.Events(), rewrite.ModuleName)
	}
	ctx := context.Background()

	// Non-bash tools, wrong events, and empty commands pass through unchanged.
	for _, in := range []event.HookInput{
		{Event: event.PreToolUse, ToolName: "Read", ToolInput: map[string]any{"command": "git status"}},
		{Event: event.PostToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "git status"}},
		{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "   "}},
	} {
		if dec, err := h.Handle(ctx, in); err != nil || dec.Action != event.ActionAllow {
			t.Fatalf("passthrough(%+v) = %+v, %v; want allow", in, dec, err)
		}
	}

	// Default mode wraps git status; a session codemode file strips rtk, while explicit CodeMode="off" overrides it.
	dec, err := h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("wrap Bash = %+v, %v; want rewrite to rtk git status", dec, err)
	}
	sessDir := filepath.Join(tmp, "shellwrap", "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "sess-cm"), []byte(`{"mode":"on"}`), 0o600); err != nil {
		t.Fatalf("write session mode: %v", err)
	}
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "sess-cm", ToolInput: map[string]any{"command": "rtk git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "git status" {
		t.Fatalf("session codemode strip = %+v, %v; want rewrite to git status", dec, err)
	}
	// Traversal session IDs are rejected, and explicit CodeMode="off" takes precedence over session files.
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "../sess-cm", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("traversal session ID = %+v, %v; want safe fallback wrap", dec, err)
	}
	off := rewrite.New(rewrite.Options{StateDir: tmp, CodeMode: "off"})
	dec, err = off.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Bash", SessionID: "sess-cm", ToolInput: map[string]any{"command": "git status"}})
	if err != nil || dec.Action != event.ActionRewrite || dec.UpdatedInput["command"] != "rtk git status" {
		t.Fatalf("explicit off override = %+v, %v; want wrap", dec, err)
	}
}
