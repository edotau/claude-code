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

func stopInput(cwd string) *core.Input {
	return core.ParseInput(strings.NewReader(`{"hook_event_name":"Stop","cwd":"` + cwd + `"}`))
}

func TestSweepLeavesUnownedDraftsAndReportsOnce(t *testing.T) {
	cfg := rootEnv(t)
	repoB := hosttest.Repo(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "old-words.md", planTemplate)
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(draft, past, past); err != nil {
		t.Fatal(err)
	}
	if note := SweepRoot(stopInput(repoB)); !strings.Contains(note, draft) {
		t.Fatalf("first sweep note = %q, want it to name %s", note, draft)
	}
	if note := SweepRoot(stopInput(repoB)); note != "" {
		t.Fatalf("second sweep repeats the report: %q", note)
	}
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("an unowned draft must stay at the root: %v", err)
	}
	if n := countPlanFiles(t, plans.Home(repoB)); n != 0 {
		t.Fatalf("the stopping session's repo received %d file(s)", n)
	}
}

func TestSweepFilesAbandonedDraftIntoItsOwnerRepoNotTheStoppingOne(t *testing.T) {
	cfg := rootEnv(t)
	repoA, repoB := hosttest.Repo(t), hosttest.Repo(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "owned-words.md", planTemplate)
	mirrorRun(t, "plan-mode mirror in repo A", "Write", repoA, draft)
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(draft, past, past); err != nil {
		t.Fatal(err)
	}
	SweepRoot(stopInput(repoB))
	wantMirrorFile(t, filepath.Join(plans.Home(repoA), dateStamp()+"-widget-refactor.md"), planTemplate, "owner repo plan")
	if n := countPlanFiles(t, plans.Home(repoB)); n != 0 {
		t.Fatalf("the stopping repo received %d file(s)", n)
	}
	wantRootEmpty(t, cfg)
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
	if !ok || !strings.HasPrefix(cmd, "mkdir -p \""+filepath.Dir(want)+"\" && ") || !strings.Contains(cmd, "cat > "+want+" ") ||
		strings.Contains(cmd, "elsewhere") || !strings.Contains(res.Context, want) {
		t.Fatalf("strayBash = %+v, ok=%v, want the command rewritten to %s", res, ok, want)
	}
}

func TestSweepResyncsRecordedDraftIntoItsDestWithoutSecondCopy(t *testing.T) {
	cfg := rootEnv(t)
	draft := writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", planTemplate)
	mirrorRun(t, "plan-mode mirror", "Write", cfg, draft) // no mode: records the dest and keeps the draft
	edited := strings.Replace(planTemplate, "why\n", "edited after the mirror\n", 1)
	writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", edited)
	stop := core.ParseInput(strings.NewReader(`{"hook_event_name":"Stop","cwd":"` + cfg + `"}`))
	quiet := time.Now().Add(-30 * time.Minute)
	if err := os.Chtimes(draft, quiet, quiet); err != nil {
		t.Fatal(err)
	}
	SweepRoot(stop)
	if _, err := os.Stat(draft); err != nil {
		t.Fatalf("a recorded draft quiet for 30 minutes belongs to a live plan session: %v", err)
	}
	past := time.Now().Add(-2 * sweepAbandonedAge)
	if err := os.Chtimes(draft, past, past); err != nil {
		t.Fatal(err)
	}
	SweepRoot(stop)
	wantMirrorFile(t, filepath.Join(plans.Home(cfg), dateStamp()+"-widget-refactor.md"), edited, "re-synced plan")
	if n := countPlanFiles(t, plans.Home(cfg)); n != 1 {
		t.Fatalf("home holds %d files, want 1", n)
	}
	wantRootEmpty(t, cfg)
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
