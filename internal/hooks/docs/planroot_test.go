package docs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// rootEnv points the config at a temp dir and returns it with an empty plans root.
func rootEnv(t *testing.T) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	return cfg
}

// writeRun feeds one Write PostToolUse made outside plan mode.
func writeRun(t *testing.T, cwd, path string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Write", "cwd": cwd,
		"permission_mode": "default", "tool_input": map[string]string{"file_path": path}})
	if err != nil {
		t.Fatal(err)
	}
	if code := Mirror(core.ParseInput(bytes.NewReader(b)), &bytes.Buffer{}); code != core.ExitProceed {
		t.Fatalf("Mirror = %d", code)
	}
}

func wantRootEmpty(t *testing.T, cfg string) {
	t.Helper()
	if n := countPlanFiles(t, filepath.Join(cfg, "plans")); n != 0 {
		t.Fatalf("plans root still holds %d file(s)", n)
	}
}

func TestRootDraftMovesToDatedHomeAndRootIsEmpty(t *testing.T) {
	cfg := rootEnv(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", planTemplate)
	writeRun(t, cfg, draft)
	wantMirrorFile(t, filepath.Join(plans.Home(cfg), dateStamp()+"-widget-refactor.md"), planTemplate, "moved plan")
	wantRootEmpty(t, cfg)
}

func TestRootDraftAlreadyFiledIsDeletedWithoutSecondCopy(t *testing.T) {
	cfg := rootEnv(t)
	plansDir := filepath.Join(cfg, "plans")
	writeRun(t, cfg, writeMirrorDraft(t, plansDir, "aaa-words.md", planTemplate))
	writeRun(t, cfg, writeMirrorDraft(t, plansDir, "bbb-words.md", planTemplate))
	if n := countPlanFiles(t, plans.Home(cfg)); n != 1 {
		t.Fatalf("home holds %d files, want 1", n)
	}
	wantRootEmpty(t, cfg)
}

func TestNonPlanRootFileMovesToDatedName(t *testing.T) {
	cfg := rootEnv(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "scratch-notes.md", "just words\n")
	writeRun(t, cfg, draft)
	wantMirrorFile(t, filepath.Join(plans.Home(cfg), dateStamp()+"-scratch-notes.md"), "just words\n", "moved note")
	wantRootEmpty(t, cfg)
}

func TestSweepLeavesUnownedDraftsAndReportsOnce(t *testing.T) {
	cfg := rootEnv(t)
	repoB := hosttest.Repo(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "old-words.md", planTemplate)
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(draft, past, past); err != nil {
		t.Fatal(err)
	}
	if note := SweepRoot(); !strings.Contains(note, draft) {
		t.Fatalf("first sweep note = %q, want it to name %s", note, draft)
	}
	if note := SweepRoot(); note != "" {
		t.Fatalf("second sweep repeats the report: %q", note)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("an unowned draft must stay at the root: %v", err)
	}
	if n := countPlanFiles(t, plans.Home(repoB)); n != 0 {
		t.Fatalf("the stopping session's repo received %d file(s)", n)
	}
}

func TestWriteToWrongPlansFolderIsRewrittenToHome(t *testing.T) {
	cfg := rootEnv(t)
	wrong := filepath.Join(cfg, "plans", "elsewhere", "2026-11-29-new-thing.md")
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Write", "cwd": cfg,
		"tool_input": map[string]string{"file_path": wrong, "content": planTemplate}})
	in := core.ParseInput(bytes.NewReader(b))
	dest, err := planDest(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(plans.Home(cfg), "2026-11-29-new-thing.md"); dest != want {
		t.Fatalf("dest = %q, want %q", dest, want)
	}
}

func TestBashWriteToWrongPlansFolderIsRewritten(t *testing.T) {
	cfg := rootEnv(t)
	wrong := filepath.Join(cfg, "plans", "elsewhere", "2026-11-29-new-thing.md")
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": cfg,
		"tool_input": map[string]string{"command": "mkdir -p " + filepath.Dir(wrong) + " && cat > " + wrong + " <<'EOF'\nbody\nEOF"}})
	res, ok := strayBash(core.ParseInput(bytes.NewReader(b)))
	want := filepath.Join(plans.Home(cfg), "2026-11-29-new-thing.md")
	cmd, _ := res.UpdatedInput["command"].(string)
	if !ok || !strings.HasPrefix(cmd, "mkdir -p "+filepath.Dir(want)+" && ") || !strings.Contains(cmd, "cat > "+want+" ") ||
		strings.Contains(cmd, "elsewhere") || !strings.Contains(res.Context, want) {
		t.Fatalf("strayBash = %+v, ok=%v, want the command rewritten to %s", res, ok, want)
	}
}

func TestMirrorResultTellsTheModelWhereThePlanMoved(t *testing.T) {
	cfg := rootEnv(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", planTemplate)
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Write", "cwd": cfg,
		"permission_mode": "default", "tool_input": map[string]string{"file_path": draft}})
	res := MirrorResult(core.ParseInput(bytes.NewReader(b)))
	want := filepath.Join(plans.Home(cfg), dateStamp()+"-widget-refactor.md")
	if !strings.Contains(res.Context, "plan filed at "+want) || !strings.Contains(res.Context, "edit "+want) {
		t.Fatalf("context = %q", res.Context)
	}
}

func TestSweepNeverWritesOverADatedPlan(t *testing.T) {
	cfg := rootEnv(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", planTemplate)
	mirrorRun(t, "plan-mode mirror", "Write", cfg, draft) // no mode: records the dest and keeps the draft
	dated := filepath.Join(plans.Home(cfg), dateStamp()+"-widget-refactor.md")
	edited := strings.Replace(planTemplate, "why\n", "edited in the dated plan\n", 1)
	if err := os.WriteFile(dated, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * sweepAbandonedAge)
	if err := os.Chtimes(draft, past, past); err != nil {
		t.Fatal(err)
	}
	if note := SweepRoot(); !strings.Contains(note, draft) {
		t.Fatalf("note = %q, want the abandoned draft named", note)
	}
	wantMirrorFile(t, dated, edited, "dated plan")
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("the sweep must leave the draft: %v", err)
	}
}

func TestBashRewritesEveryMisplacedPlanInOneCommand(t *testing.T) {
	cfg := rootEnv(t)
	a, b := filepath.Join(cfg, "plans", "elsewhere", "2026-11-29-one.md"), filepath.Join(cfg, "plans", "other", "2026-11-29-two.md")
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": cfg,
		"tool_input": map[string]string{"command": "echo 1 > " + a + " && echo 2 > " + b}})
	res, ok := strayBash(core.ParseInput(bytes.NewReader(payload)))
	cmd, _ := res.UpdatedInput["command"].(string)
	home := plans.Home(cfg)
	if !ok || strings.Contains(cmd, "elsewhere") || strings.Contains(cmd, "other") ||
		!strings.Contains(cmd, "> "+filepath.Join(home, "2026-11-29-one.md")) || !strings.Contains(cmd, "> "+filepath.Join(home, "2026-11-29-two.md")) {
		t.Fatalf("strayBash = %+v, want both targets rewritten into %s", res, home)
	}
}

func TestBashSameBasenameFromTwoFoldersGetsDistinctDestinations(t *testing.T) {
	cfg := rootEnv(t)
	a, b := filepath.Join(cfg, "plans", "elsewhere", "2026-11-29-same.md"), filepath.Join(cfg, "plans", "other", "2026-11-29-same.md")
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": cfg,
		"tool_input": map[string]string{"command": "echo 1 > " + a + " && echo 2 > " + b}})
	res, ok := strayBash(core.ParseInput(bytes.NewReader(payload)))
	cmd, _ := res.UpdatedInput["command"].(string)
	home := plans.Home(cfg)
	if !ok || !strings.Contains(cmd, "> "+filepath.Join(home, "2026-11-29-same.md")+" ") ||
		!strings.Contains(cmd, "> "+filepath.Join(home, "2026-11-29-same-2.md")) {
		t.Fatalf("strayBash = %+v, want two distinct destinations in %s", res, home)
	}
}

func TestBashRewriteQuotesADestinationWithASpace(t *testing.T) {
	cfg := filepath.Join(rootEnv(t), "my config")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	wrong := filepath.Join(cfg, "plans", "elsewhere", "2026-11-29-new-thing.md")
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": cfg,
		"tool_input": map[string]string{"command": "echo 1 > " + wrong}})
	res, ok := strayBash(core.ParseInput(bytes.NewReader(payload)))
	cmd, _ := res.UpdatedInput["command"].(string)
	want := filepath.Join(plans.Home(cfg), "2026-11-29-new-thing.md")
	if !ok || !strings.Contains(cmd, "> '"+want+"'") || !strings.HasPrefix(cmd, "mkdir -p '"+filepath.Dir(want)+"' && ") {
		t.Fatalf("strayBash command = %q, want the paths single-quoted", cmd)
	}
}
