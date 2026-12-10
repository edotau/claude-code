package guide_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

func TestGuideMissingDBAndUnmatchedEvents(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	h := guide.New(guide.Options{StateDir: tmp, ConfigDir: tmp})
	if h.Name() != guide.ModuleName || len(h.Events()) != 4 {
		t.Fatalf("handler metadata = (%q, %d events), want (%q, 4)", h.Name(), len(h.Events()), guide.ModuleName)
	}
	ctx := context.Background()

	cases := []event.HookInput{
		{Event: event.UserPromptSubmit, Prompt: "   "},
		{Event: event.Stop, Prompt: "ignored event"},
		{Event: event.UserPromptSubmit, SessionID: "s1", Prompt: "missing index database"},
	}
	for _, in := range cases {
		dec, err := h.Handle(ctx, in)
		if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
			t.Fatalf("Handle(%+v) = %+v, %v; want silent allow", in, dec, err)
		}
	}
}

func TestGuideRecallAndSessionDedup(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	rulesDir := filepath.Join(tmp, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatalf("mkdir rules: %v", err)
	}
	ruleBody := "# Alpha Rule\n\nAlways verify widget checksums before deploying artifacts.\n"
	if err := os.WriteFile(filepath.Join(rulesDir, "alpha.md"), []byte(ruleBody), 0o600); err != nil {
		t.Fatalf("write rule: %v", err)
	}
	ctx := context.Background()
	manifest := instruction.DefaultManifest()
	dbPath := filepath.Join(tmp, "instruction", "guidance.db")
	idx, err := instruction.Open(ctx, tmp, dbPath, manifest)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	if _, err := idx.Build(ctx); err != nil {
		_ = idx.Close()
		t.Fatalf("build index: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("close index: %v", err)
	}

	opts := guide.Options{StateDir: tmp, ConfigDir: tmp, DBPath: dbPath, Manifest: &manifest, MaxBytes: 1024, Floor: -1}
	h := guide.New(opts)
	prompt := event.HookInput{Event: event.UserPromptSubmit, SessionID: "sess-1", Prompt: "verify widget checksums"}
	dec, err := h.Handle(ctx, prompt)
	if err != nil || dec.Action != event.ActionContext || !strings.Contains(dec.AdditionalContext, "Alpha Rule") || len(dec.AdditionalContext) > opts.MaxBytes {
		t.Fatalf("first recall = %+v, %v; want bounded context containing Alpha Rule", dec, err)
	}
	// Repeat calls in the same session (including a fresh handler) skip seen sections; other sessions still match.
	if dec, err := h.Handle(ctx, prompt); err != nil || dec.Action != event.ActionAllow {
		t.Fatalf("repeat recall = %+v, %v; want allow after dedup", dec, err)
	}
	if dec, err := guide.New(opts).Handle(ctx, prompt); err != nil || dec.Action != event.ActionAllow {
		t.Fatalf("persisted dedup recall = %+v, %v; want allow from session cache", dec, err)
	}
	prompt.SessionID = "sess-2"
	if dec, err := h.Handle(ctx, prompt); err != nil || dec.Action != event.ActionContext {
		t.Fatalf("other session recall = %+v, %v; want context", dec, err)
	}
}

func TestGuideInstructionsLoadedSuppressesCoreRecall(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	manifest := instruction.DefaultManifest()
	manifest.Sources = []instruction.SourceSpec{
		{Glob: "CLAUDE.md", Tier: instruction.TierCore, Scope: "global"},
		{Glob: "rules/*.md", Tier: instruction.TierRecall, Scope: "global"},
	}
	dbPath := seedCoreAndSkillIndex(t, tmp, manifest)
	ctx := context.Background()
	h := guide.New(guide.Options{StateDir: tmp, ConfigDir: tmp, DBPath: dbPath, Manifest: &manifest, MaxBytes: 2048, Floor: -1})
	loadDec, err := h.Handle(ctx, event.HookInput{
		Event:      event.InstructionsLoaded,
		SessionID:  "sess-core",
		CWD:        tmp,
		FilePath:   filepath.Join(tmp, "CLAUDE.md"),
		LoadReason: "session_start",
	})
	if err != nil || loadDec.Action != event.ActionAllow {
		t.Fatalf("InstructionsLoaded = (%+v, %v), want silent allow", loadDec, err)
	}
	promptDec, err := h.Handle(ctx, event.HookInput{
		Event:     event.UserPromptSubmit,
		SessionID: "sess-core",
		CWD:       tmp,
		Prompt:    "widget invariants deployment workflow",
	})
	if err != nil || promptDec.Action != event.ActionContext {
		t.Fatalf("UserPromptSubmit = (%+v, %v), want context for recall skill", promptDec, err)
	}
	if strings.Contains(promptDec.AdditionalContext, "Core Rule") || !strings.Contains(promptDec.AdditionalContext, "Widget Skill") {
		t.Fatalf("core section must be suppressed while recall skill still fires:\n%s", promptDec.AdditionalContext)
	}
}

func seedCoreAndSkillIndex(t *testing.T, root string, manifest instruction.Manifest) string {
	t.Helper()
	skillDir := filepath.Join(root, "rules") // word matches on a prompt recall rules only
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# Core Rule\n\nVerify widget invariants on every build.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "widget.md"), []byte("# Widget Skill\n\nWidget deployment workflow steps.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "instruction", "guidance.db")
	idx, err := instruction.Open(context.Background(), root, dbPath, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.Build(context.Background()); err != nil {
		_ = idx.Close()
		t.Fatal(err)
	}
	if err := idx.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}
