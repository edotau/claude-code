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
	"github.com/edotau/claude-code/internal/platform/paths"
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

func TestSweepRootFilesOnlyOldDrafts(t *testing.T) {
	cfg := rootEnv(t)
	plansDir := filepath.Join(cfg, "plans")
	old := writeMirrorDraft(t, plansDir, "old-words.md", planTemplate)
	fresh := writeMirrorDraft(t, plansDir, "fresh-words.md", "# Other\n")
	past := time.Now().Add(-2 * sweepMinAge)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	SweepRoot(core.ParseInput(strings.NewReader(`{"hook_event_name":"Stop","cwd":"` + cfg + `"}`)))
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old draft kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh draft must stay for its live session: %v", err)
	}
	wantMirrorFile(t, filepath.Join(plans.Home(cfg), dateStamp()+"-widget-refactor.md"), planTemplate, "swept plan")
}

func TestStaleFolderCopyArchivedAndRealFolderUntouched(t *testing.T) {
	cfg := rootEnv(t)
	repo := hosttest.Repo(t)
	hosttest.In(t, repo, "remote", "add", "origin", "https://example.invalid/acme/widget.git")
	name := "2026-11-01-widget-refactor.md"
	stale := writeMirrorDraft(t, filepath.Join(cfg, "plans", paths.CheckoutFolderName(repo)), name, planTemplate)
	real := writeMirrorDraft(t, filepath.Join(cfg, "plans", "other-repo"), name, planTemplate)
	writeRun(t, repo, writeMirrorDraft(t, filepath.Join(cfg, "plans"), "wobbly-words.md", planTemplate))
	wantMirrorFile(t, filepath.Join(cfg, "plans", "widget", dateStamp()+"-widget-refactor.md"), planTemplate, "filed plan")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale copy still in place: %v", err)
	}
	wantMirrorFile(t, filepath.Join(paths.MemoryStoreDir(), "archive", "plans", "widget", name), planTemplate, "archived copy")
	wantMirrorFile(t, real, planTemplate, "real repo folder plan")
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
		"tool_input": map[string]string{"command": "cat > " + wrong + " <<'EOF'\nbody\nEOF"}})
	res, ok := strayBash(core.ParseInput(bytes.NewReader(b)))
	want := filepath.Join(plans.Home(cfg), "2026-11-29-new-thing.md")
	cmd, _ := res.UpdatedInput["command"].(string)
	if !ok || !strings.HasPrefix(cmd, "cat > "+want+" ") || !strings.Contains(res.Context, want) {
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
	past := time.Now().Add(-2 * sweepRecordedAge)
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
