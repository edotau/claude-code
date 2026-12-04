package refs_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/store/statefile"
)

func initRefsRepo(t *testing.T) (string, string) {
	t.Helper()
	for _, entry := range os.Environ() {
		if k, v, _ := strings.Cut(entry, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, v)
			_ = os.Unsetenv(k)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "home"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ATTR_NOSYSTEM", "1")
	repo := filepath.Join(root, "demo")
	run := func(dir string, args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run(root, "init", "--quiet", "--initial-branch=main", "--template=", repo)
	run(repo, "config", "user.name", "Tester")
	run(repo, "config", "user.email", "tester@example.invalid")
	run(repo, "commit", "--quiet", "--allow-empty", "-m", "init")
	return repo, run(repo, "rev-parse", "HEAD")
}

func TestRefNamingAndRegistry(t *testing.T) {
	if got := refs.LandedRef("alpha"); got != "refs/lanes/alpha/landed" {
		t.Fatalf("LandedRef = %q", got)
	}
	if got := refs.ReviewRef("abcdef0"); got != "refs/lanes-review/abcdef0" {
		t.Fatalf("ReviewRef = %q", got)
	}
	qref := refs.QueueRefFor("main", "alpha", time.Unix(1, 0))
	if !qref.IsValid() || qref.Target() != "main" || qref.Lane() != "alpha" {
		t.Fatalf("QueueRefFor = %q", qref)
	}
	reg, writers := statefile.NewRegistry(), statefile.NewWriterManifest()
	if err := refs.Register(reg, writers); err != nil {
		t.Fatal(err)
	}
	if !writers.Allowed(refs.WriterPackage, "lanes/demo/landed-202612.jsonl") {
		t.Fatal("writer manifest did not allow ledger pattern")
	}
	if _, err := refs.WriteQueue(t.Context(), t.TempDir(), "bad/seq", map[string]int{"x": 1}, ""); err == nil {
		t.Fatal("WriteQueue accepted slash in sequence")
	}
	if _, err := refs.WriteReview(t.Context(), t.TempDir(), "not-hex", []byte("{}"), ""); err == nil {
		t.Fatal("WriteReview accepted non-hex patch-id")
	}
}

func TestCASQueueParentsAndLedger(t *testing.T) {
	repo, head := initRefsRepo(t)
	ctx := t.Context()
	oid, err := refs.WriteJSON(ctx, repo, "refs/lanes/alpha/meta", map[string]string{"k": "v"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := refs.WriteJSON(ctx, repo, "refs/lanes/alpha/meta", map[string]string{"k": "v2"}, ""); !errors.Is(err, refs.ErrConflict) {
		t.Fatalf("stale WriteJSON err = %v; want ErrConflict", err)
	}
	var got map[string]string
	if readOID, ok, err := refs.ReadJSON(ctx, repo, "refs/lanes/alpha/meta", &got); err != nil || !ok || readOID != oid || got["k"] != "v" {
		t.Fatalf("ReadJSON = %q, %v, %v, %v", readOID, ok, got, err)
	}
	if err := refs.CASDelete(ctx, repo, "refs/lanes/alpha/meta", oid); err != nil {
		t.Fatal(err)
	}
	qref, err := refs.Enqueue(ctx, repo, "main", "alpha", head, time.Unix(10, 0))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := refs.ListQueue(ctx, repo, "main")
	if err != nil || len(entries) != 1 || entries[0].Ref != qref || entries[0].TipOID != head {
		t.Fatalf("ListQueue = %+v, %v", entries, err)
	}
	if err := refs.Dequeue(ctx, repo, qref, head); err != nil {
		t.Fatal(err)
	}
	if _, err := refs.WriteParents(ctx, repo, "beta", []ids.LaneName{"c", "a", "c"}, ""); err != nil {
		t.Fatal(err)
	}
	parents, _, err := refs.ReadParents(ctx, repo, "beta")
	if err != nil || !slices.Equal(parents.Parents, []ids.LaneName{"a", "c"}) {
		t.Fatalf("ReadParents = %+v, %v", parents, err)
	}
	stateDir, at := t.TempDir(), time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	rec := subagents.LandReceipt{Schema: 1, Lane: "alpha", TipOID: head, AfterOID: head, Result: status.LandLanded, At: at}
	if err := refs.AppendReceipt(stateDir, repo, rec); err != nil {
		t.Fatal(err)
	}
	var scanned []subagents.LandReceipt
	if err := refs.ScanLedger(stateDir, "demo", at, func(r subagents.LandReceipt) error {
		scanned = append(scanned, r)
		return nil
	}); err != nil || len(scanned) != 1 || scanned[0].Lane != "alpha" {
		t.Fatalf("ScanLedger = %+v, %v", scanned, err)
	}
}
