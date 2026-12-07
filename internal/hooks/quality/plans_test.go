package quality_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/quality"
)

func TestPlanDraftAndFilingDiagnostics(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	plansDir := filepath.Join(repo, "plans")
	draftsDir := filepath.Join(repo, "drafts")
	if err := os.MkdirAll(plansDir, 0o755); err != nil {
		t.Fatalf("mkdir plans: %v", err)
	}
	if err := os.MkdirAll(draftsDir, 0o755); err != nil {
		t.Fatalf("mkdir drafts: %v", err)
	}
	h := quality.New(quality.Options{StateDir: t.TempDir(), RepoRoot: repo, PlansDir: "plans", DraftsDir: "drafts"})
	if h.Name() != "quality" || !slices.Contains(h.Events(), event.PostToolUse) {
		t.Fatalf("handler metadata = (%q, %v), want quality on PostToolUse", h.Name(), h.Events())
	}
	ctx := context.Background()

	// Unrelated files and non-edit calls produce a silent allow.
	dec, err := h.Handle(ctx, event.HookInput{Event: event.PostToolUse, ToolName: "Write", ToolInput: map[string]any{"file_path": filepath.Join(repo, "main.go")}})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("non-plan edit = %+v, %v; want silent allow", dec, err)
	}
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PreToolUse, ToolName: "Write", ToolInput: map[string]any{"file_path": filepath.Join(draftsDir, "idea.md")}})
	if err != nil || dec.Action != event.ActionAllow {
		t.Fatalf("PreToolUse = %+v, %v; want allow", dec, err)
	}

	// Drafts emit a filing reminder; badly named or unindexed plans emit naming/index diagnostics.
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PostToolUse, ToolName: "Write", ToolInput: map[string]any{"file_path": filepath.Join(draftsDir, "idea.md")}})
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "draft") {
		t.Fatalf("draft edit = %+v, %v; want draft advisory", dec, err)
	}
	badPlan := filepath.Join(plansDir, "bad_name.md")
	if err := os.WriteFile(badPlan, []byte("# Bad Plan\n"), 0o600); err != nil {
		t.Fatalf("write bad plan: %v", err)
	}
	dec, err = h.Handle(ctx, event.HookInput{Event: event.PostToolUse, ToolName: "Edit", ToolInput: map[string]any{"file_path": badPlan}})
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "plan-name") || !strings.Contains(dec.AdditionalContext, "plan-index-") {
		t.Fatalf("bad plan edit = %+v, %v; want plan-name and plan-index diagnostics", dec, err)
	}
}

func TestPlanCleanAndCanceledContext(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	repo := t.TempDir()
	plansDir := filepath.Join(repo, "plans")
	draftsDir := filepath.Join(repo, "drafts")
	if err := os.MkdirAll(plansDir, 0o755); err != nil {
		t.Fatalf("mkdir plans: %v", err)
	}
	if err := os.MkdirAll(draftsDir, 0o755); err != nil {
		t.Fatalf("mkdir drafts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plansDir, "2026-12-04-clean-plan.md"), []byte("# Clean Plan\n"), 0o600); err != nil {
		t.Fatalf("write plan: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plansDir, "README.md"), []byte("# Plans\n\n- [Clean](2026-12-04-clean-plan.md)\n"), 0o600); err != nil {
		t.Fatalf("write index: %v", err)
	}
	h := quality.New(quality.Options{StateDir: t.TempDir(), RepoRoot: repo, PlansDir: "plans", DraftsDir: "drafts"})

	dec, err := h.Handle(context.Background(), event.HookInput{
		Event: event.PostToolUse, ToolName: "Edit", ToolInput: map[string]any{"file_path": "plans/2026-12-04-clean-plan.md"},
	})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("clean plan edit = %+v, %v; want silent allow", dec, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dec, err = h.Handle(ctx, event.HookInput{
		Event: event.PostToolUse, ToolName: "Write", ToolInput: map[string]any{"file_path": filepath.Join(draftsDir, "idea.md")},
	})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("canceled context = %+v, %v; want silent allow", dec, err)
	}
}
