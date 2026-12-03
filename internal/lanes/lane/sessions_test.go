package lane

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func writeSessionFixture(t *testing.T, configDir, repoPath, id, cwd string, withSubdir bool) string {
	t.Helper()
	dir := filepath.Join(configDir, "projects", paths.ProjectSlug(repoPath))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","cwd":"` + cwd + `","sessionId":"` + id + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if withSubdir {
		sub := filepath.Join(dir, id, "subagents")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "a.jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func requireFile(t *testing.T, p string, want bool) {
	t.Helper()
	if paths.IsFile(p) != want {
		t.Fatalf("IsFile(%q) = %v, want %v", p, !want, want)
	}
}

func TestRehomeSessionsMovesTranscriptAndSkipsExisting(t *testing.T) {
	cfg := t.TempDir()
	mainDir := filepath.Join(t.TempDir(), "myrepo")
	laneDir := filepath.Join(t.TempDir(), "worktrees", "myrepo", "feat-a")

	laneProj := writeSessionFixture(t, cfg, laneDir, "sess-1", laneDir, true)
	writeSessionFixture(t, cfg, laneDir, "sess-dup", laneDir, false)
	mainProj := writeSessionFixture(t, cfg, mainDir, "sess-dup", mainDir, false)
	if err := os.WriteFile(filepath.Join(mainProj, "sess-dup.jsonl"), []byte("keep-main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := RehomeSessions(cfg, laneDir, mainDir)
	if err != nil || n != 1 {
		t.Fatalf("RehomeSessions = (%d, %v), want (1, nil)", n, err)
	}
	requireFile(t, filepath.Join(mainProj, "sess-1.jsonl"), true)
	requireFile(t, filepath.Join(mainProj, "sess-1", "subagents", "a.jsonl"), true)
	requireFile(t, filepath.Join(laneProj, "sess-dup.jsonl"), true)
	got, _ := os.ReadFile(filepath.Join(mainProj, "sess-dup.jsonl"))
	if string(got) != "keep-main\n" {
		t.Fatalf("existing main session clobbered: %q", string(got))
	}
}

func TestRehomeOrphanedSessionsProvesCWDAndSkipsSiblingPrefix(t *testing.T) {
	cfg, root := t.TempDir(), t.TempDir()
	mainDir := filepath.Join(root, "claude")
	lanesRoot := filepath.Join(root, "worktrees", "claude")
	goneLane := filepath.Join(lanesRoot, "quick-111111")
	liveLane := filepath.Join(lanesRoot, "quick-222222")
	siblingRepoLane := filepath.Join(root, "worktrees", "claude-other", "quick-333333")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatal(err)
	}

	goneProj := writeSessionFixture(t, cfg, goneLane, "orphan-1", goneLane, false)
	liveProj := writeSessionFixture(t, cfg, liveLane, "live-1", liveLane, false)
	siblingProj := writeSessionFixture(t, cfg, siblingRepoLane, "other-1", siblingRepoLane, false)

	dryCount, err := RehomeOrphanedSessions(cfg, lanesRoot, mainDir, []string{liveLane}, true)
	if err != nil || dryCount != 1 {
		t.Fatalf("dryRun = (%d, %v), want (1, nil)", dryCount, err)
	}
	requireFile(t, filepath.Join(goneProj, "orphan-1.jsonl"), true)

	moved, err := RehomeOrphanedSessions(cfg, lanesRoot, mainDir, []string{liveLane}, false)
	if err != nil || moved != 1 {
		t.Fatalf("apply = (%d, %v), want (1, nil)", moved, err)
	}
	requireFile(t, filepath.Join(projectDir(cfg, mainDir), "orphan-1.jsonl"), true)
	requireFile(t, filepath.Join(liveProj, "live-1.jsonl"), true)
	requireFile(t, filepath.Join(siblingProj, "other-1.jsonl"), true)
	if paths.FileExists(goneProj) {
		t.Fatal("empty orphan project dir should be removed")
	}
}

func TestFindSessionResolvesLiveThenOrphan(t *testing.T) {
	cfg, root := t.TempDir(), t.TempDir()
	mainDir := filepath.Join(root, "repo")
	lanesRoot := filepath.Join(root, "worktrees", "repo")
	liveLane := filepath.Join(lanesRoot, "feat-live")
	goneLane := filepath.Join(lanesRoot, "feat-gone")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatal(err)
	}

	writeSessionFixture(t, cfg, liveLane, "id-live", liveLane, false)
	goneProj := writeSessionFixture(t, cfg, goneLane, "id-gone", goneLane, false)

	wt, orphan := FindSession(cfg, lanesRoot, mainDir, "id-live", []Meta{{Name: "feat-live", Path: liveLane}})
	if wt != liveLane || orphan != "" {
		t.Fatalf("live lookup = (%q, %q), want (%q, \"\")", wt, orphan, liveLane)
	}
	wt, orphan = FindSession(cfg, lanesRoot, mainDir, "id-gone", []Meta{{Name: "feat-live", Path: liveLane}})
	if wt != "" || orphan != goneProj {
		t.Fatalf("orphan lookup = (%q, %q), want (\"\", %q)", wt, orphan, goneProj)
	}
}

func TestRehomeSessionsSkipsSubdirCollisionAndLiveSubdir(t *testing.T) {
	cfg, root := t.TempDir(), t.TempDir()
	mainDir := filepath.Join(root, "repo")
	lanesRoot := filepath.Join(root, "worktrees", "repo")
	laneDir := filepath.Join(lanesRoot, "feat-a")

	laneProj := writeSessionFixture(t, cfg, laneDir, "sess-col", laneDir, true)
	dstSub := filepath.Join(projectDir(cfg, mainDir), "sess-col")
	if err := os.MkdirAll(dstSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := RehomeSessions(cfg, laneDir, mainDir); err != nil || n != 0 {
		t.Fatalf("collision RehomeSessions = (%d, %v), want (0, nil)", n, err)
	}
	requireFile(t, filepath.Join(laneProj, "sess-col.jsonl"), true)
	requireFile(t, filepath.Join(laneProj, "sess-col", "subagents", "a.jsonl"), true)

	liveLane := filepath.Join(lanesRoot, "live-a")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatal(err)
	}
	deletedSub := filepath.Join(liveLane, "removed-subdir")
	subProj := writeSessionFixture(t, cfg, deletedSub, "sub-1", deletedSub, false)
	if n, err := RehomeOrphanedSessions(cfg, lanesRoot, mainDir, []string{liveLane}, false); err != nil || n != 0 {
		t.Fatalf("live subdir RehomeOrphanedSessions = (%d, %v), want (0, nil)", n, err)
	}
	requireFile(t, filepath.Join(subProj, "sub-1.jsonl"), true)
}
