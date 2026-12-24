//go:build regression

package analyze

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// settleRepo is a throwaway checkout holding committed, staged, dirty and untracked owner files.
type settleRepo struct {
	*testing.T
	root  string
	past  time.Time
	older time.Time
}

func (r settleRepo) git(args ...string) string {
	r.Helper()
	args = append([]string{"-C", r.root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)
	out, err := exec.CommandContext(r.Context(), "git", args...).CombinedOutput()
	if err != nil {
		r.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (r settleRepo) write(name, body string) {
	r.Helper()
	if err := os.WriteFile(filepath.Join(r.root, name), []byte(body), 0o644); err != nil {
		r.Fatal(err)
	}
}

func (r settleRepo) chtimes(rel string, ts time.Time) {
	r.Helper()
	if err := os.Chtimes(filepath.Join(r.root, rel), ts, ts); err != nil {
		r.Fatal(err)
	}
}

func (r settleRepo) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(r.root, name))
	if errors.Is(err, os.ErrNotExist) {
		return "<absent>"
	}
	return string(raw)
}

func newSettleRepo(t *testing.T) settleRepo {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-2 * time.Second).Truncate(time.Second)
	r := settleRepo{T: t, root: root, past: past, older: past.Add(-5 * time.Second)}
	r.git("init", "-q")
	r.git("config", "core.trustctime", "false")
	for _, name := range []string{"assumed.go", "dirty.go", "gone [1].go", "peer.go", "staged.go"} {
		r.write(name, "committed\n")
	}
	r.chtimes("assumed.go", r.older)
	r.chtimes("peer.go", r.past)
	r.git("add", "-A")
	r.git("commit", "-qm", "init")
	r.git("update-index", "--assume-unchanged", "assumed.go")
	r.write("dirty.go", "owner edit\n")
	r.write("untracked.go", "owner file\n")
	r.write("staged.go", "owner staged\n")
	r.git("add", "staged.go")
	r.chtimes(filepath.Join(".git", "index"), r.past)
	return r
}

// workerEdits snapshots the checkout, then changes files as a worker and one as a peer.
func (r settleRepo) workerEdits() string {
	r.Helper()
	before := r.git("status", "--porcelain")
	snap, err := Snapshot(r.Context(), SnapshotIn{Root: r.root})
	if err != nil {
		r.Fatal(err)
	}
	if now := r.git("status", "--porcelain"); now != before {
		r.Fatalf("snapshot changed the checkout:\n%s\nwas\n%s", now, before)
	}
	r.write("assumed.go", "assm edit\n")
	r.chtimes("assumed.go", r.older)
	r.write("dirty.go", "owner edit\nworker edit\n")
	r.write("untracked.go", "worker rewrote\n")
	r.write("new.go", "worker file\n")
	if err := os.Remove(filepath.Join(r.root, "gone [1].go")); err != nil {
		r.Fatal(err)
	}
	r.write("peer.go", "peer edit\n")
	r.chtimes("peer.go", r.past)
	return snap.Tree
}

func (r settleRepo) settle(tree, verdict string, want map[string]string) SettleOut {
	r.Helper()
	out, err := Settle(r.Context(), SettleIn{Root: r.root, StateDir: r.TempDir(), Suite: "s", Tree: tree, Verdict: verdict,
		ChangedFiles: []string{"assumed.go", "dirty.go", filepath.Join(r.root, "untracked.go"), "./new.go", "gone [1].go", "never-touched.go"}})
	if err != nil {
		r.Fatal(err)
	}
	for name, body := range want {
		if got := r.read(name); got != body {
			r.Errorf("%s = %q, want %q", name, got, body)
		}
	}
	return out
}

func TestSettleUndoesOnlyTheWorkersEditRegression(t *testing.T) {
	for _, verdict := range []string{"CONVERGED", ""} {
		t.Run("verdict "+verdict, func(t *testing.T) {
			r := newSettleRepo(t)
			out := r.settle(r.workerEdits(), verdict, map[string]string{
				"assumed.go": "committed\n", "dirty.go": "owner edit\n", "untracked.go": "owner file\n",
				"new.go": "<absent>", "gone [1].go": "committed\n", "peer.go": "peer edit\n", "staged.go": "owner staged\n",
			})
			if out.Kept || len(out.Reverted) != 5 || !slices.Equal(out.Left, []string{"peer.go"}) {
				t.Errorf("settled %+v", out)
			}
			patch, err := os.ReadFile(out.Patch)
			if err != nil || !strings.Contains(string(patch), "+worker edit") || strings.Contains(string(patch), "peer edit") {
				t.Errorf("patch %q: %v\n%s", out.Patch, err, patch)
			}
			r.git("apply", "--check", out.Patch)
		})
	}
}

func TestSettleKeepsAnImprovedEditRegression(t *testing.T) {
	r := newSettleRepo(t)
	out := r.settle(r.workerEdits(), "IMPROVED", map[string]string{
		"assumed.go": "assm edit\n", "dirty.go": "owner edit\nworker edit\n", "untracked.go": "worker rewrote\n",
		"new.go": "worker file\n", "gone [1].go": "<absent>", "peer.go": "peer edit\n",
	})
	if !out.Kept || out.Patch != "" || len(out.Reverted) != 0 {
		t.Errorf("settled %+v", out)
	}
}
