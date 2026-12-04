package train_test

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/flow/lane/pool"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
	"github.com/edotau/claude-code/internal/flow/lane/train"
)

type trainRepo struct {
	root, repo, config, state, base string
}

func newTrainRepo(t *testing.T) trainRepo {
	t.Helper()
	f := trainRepo{root: t.TempDir(), config: t.TempDir()}
	f.repo, f.state = filepath.Join(f.root, "repo"), filepath.Join(f.config, "state")
	// Git subprocesses must not inherit a caller's index, identity, config, hooks or repository selection.
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, value)
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", f.config)
	t.Setenv("HOME", filepath.Join(f.root, "home"))
	t.Setenv("USERPROFILE", filepath.Join(f.root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(f.root, "xdg"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_ATTR_NOSYSTEM", "1")
	git(t, f.root, "init", "--quiet", "--initial-branch=main", "--template=", f.repo)
	git(t, f.repo, "config", "user.name", "Lane Tester")
	git(t, f.repo, "config", "user.email", "lane@example.invalid")
	git(t, f.repo, "commit", "--quiet", "--allow-empty", "-m", "Initial tree")
	f.base = git(t, f.repo, "rev-parse", "HEAD")
	return f
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f trainRepo) enqueue(t *testing.T, name, file string, rejectFooter bool) refs.QueueEntry {
	t.Helper()
	lane, err := manager.Create(t.Context(), manager.CreateOpts{
		Repo: f.repo, Slug: ids.LaneName(name), Target: "main", Root: filepath.Join(f.root, "worktrees"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane.Path, file), []byte(name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rejectFooter {
		_, err := manager.Commit(t.Context(), lane.Path, "Add file\n\nCo-authored-by: Claude <assistant@example.invalid>")
		if err == nil || !strings.Contains(err.Error(), "AI-attribution footer") {
			t.Fatalf("Commit attribution error = %v", err)
		}
		if head := git(t, lane.Path, "rev-parse", "HEAD"); head != f.base {
			t.Fatalf("rejected commit changed HEAD to %s", head)
		}
		if staged := git(t, lane.Path, "diff", "--cached", "--name-only"); staged != "" {
			t.Fatalf("rejected commit staged files: %s", staged)
		}
	}
	tip, err := manager.Commit(t.Context(), lane.Path, "Add "+file)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := manager.Enqueue(t.Context(), f.repo, name)
	if err != nil || entry.TipOID != tip || entry.Ref.Lane() != lane.Name {
		t.Fatalf("Enqueue = %+v, %v; want tip %s", entry, err, tip)
	}
	return entry
}

func (f trainRepo) run(t *testing.T, command string) train.Result {
	t.Helper()
	result, err := train.Run(t.Context(), train.Options{
		Repo: f.repo, Target: "main", StateDir: f.state, Gate: command, Batch: 2,
		Pool: pool.Options{Root: filepath.Join(f.root, "scratch"), Slots: 1, CPUBudget: 1},
	})
	if err != nil || !result.Leader || len(result.Warnings) != 0 || len(result.Waiting) != 0 {
		t.Fatalf("Run = %+v, %v", result, err)
	}
	if result.Before != f.base || result.After == "" || result.After == f.base {
		t.Fatalf("target did not advance from base: %+v", result)
	}
	queue, err := refs.ListQueue(t.Context(), f.repo, "main")
	if err != nil || len(queue) != 0 {
		t.Fatalf("terminal lanes left queued: %+v, %v", queue, err)
	}
	if tip := git(t, f.repo, "rev-parse", "main"); tip != result.After {
		t.Fatalf("target = %s, want %s", tip, result.After)
	}
	if _, present, err := refs.ReadRef(t.Context(), f.repo, train.LeaderRef); err != nil || present {
		t.Fatalf("leader lease retained: present=%v, err=%v", present, err)
	}
	return result
}

func TestTrainLandsDisjointLanesInOnePass(t *testing.T) {
	f := newTrainRepo(t)
	one := f.enqueue(t, "one", "one.txt", true)
	two := f.enqueue(t, "two", "two.txt", false)
	result := f.run(t, "true")
	if len(result.Landed) != 2 || len(result.Ejected) != 0 {
		t.Fatalf("batch result = %+v", result)
	}
	entries := map[ids.LaneName]refs.QueueEntry{"one": one, "two": two}
	for _, receipt := range result.Landed {
		entry, ok := entries[receipt.Lane]
		if !ok || receipt.TipOID != entry.TipOID || receipt.Ref != entry.Ref ||
			receipt.BeforeOID != f.base || receipt.AfterOID != result.After || receipt.Result != status.LandLanded {
			t.Fatalf("lanes did not land in the same batch: %+v", receipt)
		}
		delete(entries, receipt.Lane)
		assertReceipt(t, f.repo, refs.LandedRef(receipt.Lane), receipt)
		assertAbsentRef(t, f.repo, refs.EjectedRef(receipt.Lane))
		data, err := os.ReadFile(filepath.Join(f.repo, string(receipt.Lane)+".txt"))
		if err != nil || string(data) != string(receipt.Lane)+"\n" {
			t.Fatalf("landed file = %q, %v", data, err)
		}
	}
	assertLedger(t, f, result.Landed)
	assertNoWorktreeMemory(t, f)
}

func TestTrainBisectsGateFailure(t *testing.T) {
	f := newTrainRepo(t)
	good := f.enqueue(t, "good", "good.txt", false)
	bad := f.enqueue(t, "bad", "broken.txt", false)
	// The base and good lane pass; only a tree containing the bad lane fails this shell builtin.
	result := f.run(t, "test ! -e broken.txt")
	if len(result.Landed) != 1 || len(result.Ejected) != 1 {
		t.Fatalf("bisected result = %+v", result)
	}
	landed, ejected := result.Landed[0], result.Ejected[0]
	if landed.Lane != "good" || landed.TipOID != good.TipOID || landed.Ref != good.Ref ||
		landed.Result != status.LandLanded || result.After != good.TipOID || landed.AfterOID != result.After {
		t.Fatalf("good lane = %+v", landed)
	}
	if ejected.Lane != "bad" || ejected.TipOID != bad.TipOID || ejected.Ref != bad.Ref ||
		ejected.Result != status.LandEjected || ejected.Reason != subagents.EjectGateFailed || ejected.AfterOID != "" {
		t.Fatalf("bad lane = %+v", ejected)
	}
	assertReceipt(t, f.repo, refs.LandedRef("good"), landed)
	assertReceipt(t, f.repo, refs.EjectedRef("bad"), ejected)
	assertAbsentRef(t, f.repo, refs.LandedRef("bad"))
	assertAbsentRef(t, f.repo, refs.EjectedRef("good"))
	if data, err := os.ReadFile(filepath.Join(f.repo, "good.txt")); err != nil || string(data) != "good\n" {
		t.Fatalf("good file = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(f.repo, "broken.txt")); !os.IsNotExist(err) {
		t.Fatalf("bad file landed: %v", err)
	}
	assertLedger(t, f, []subagents.LandReceipt{landed, ejected})
	assertNoWorktreeMemory(t, f)
}

func assertReceipt(t *testing.T, repo, ref string, want subagents.LandReceipt) {
	t.Helper()
	got, present, err := refs.ReadReceipt(t.Context(), repo, ref)
	if err != nil || !present || !reflect.DeepEqual(got, want) {
		t.Fatalf("receipt %s = %+v, present=%v, err=%v; want %+v", ref, got, present, err, want)
	}
}

func assertAbsentRef(t *testing.T, repo, ref string) {
	t.Helper()
	if _, present, err := refs.ReadRef(t.Context(), repo, ref); err != nil || present {
		t.Fatalf("unexpected ref %s: present=%v, err=%v", ref, present, err)
	}
}

func assertLedger(t *testing.T, f trainRepo, want []subagents.LandReceipt) {
	t.Helper()
	byPath := map[string][]subagents.LandReceipt{}
	for _, receipt := range want {
		// Use each receipt's UTC month so crossing a month boundary cannot make the test flaky.
		path := filepath.Join(f.state, "lanes", "repo", "landed-"+receipt.At.UTC().Format("200601")+".jsonl")
		byPath[path] = append(byPath[path], receipt)
	}
	for path, receipts := range byPath {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []subagents.LandReceipt
		scanner := bufio.NewScanner(strings.NewReader(string(data)))
		for scanner.Scan() {
			var row subagents.LandReceipt
			if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if err := scanner.Err(); err != nil || !reflect.DeepEqual(got, receipts) {
			t.Fatalf("ledger %s = %+v, %v; want %+v", path, got, err, receipts)
		}
	}
}

func assertNoWorktreeMemory(t *testing.T, f trainRepo) {
	t.Helper()
	for _, root := range []string{f.root, f.config} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.Name() == "worktrees" && filepath.Base(filepath.Dir(path)) == "memory" {
				t.Errorf("legacy memory/worktrees created: %s", path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
