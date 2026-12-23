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
)

func TestSettleUndoesOnlyTheWorkersEditRegression(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, verdict := range []string{"CONVERGED", "", "IMPROVED"} {
		t.Run("verdict "+verdict, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return string(out)
			}
			write := func(name, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			read := func(name string) string {
				raw, err := os.ReadFile(filepath.Join(root, name))
				if errors.Is(err, os.ErrNotExist) {
					return "<absent>"
				}
				return string(raw)
			}
			git("init", "-q")
			for _, name := range []string{"dirty.go", "gone [1].go", "peer.go", "staged.go"} {
				write(name, "committed\n")
			}
			git("add", "-A")
			git("commit", "-qm", "init")
			write("dirty.go", "owner edit\n")
			write("untracked.go", "owner file\n")
			write("staged.go", "owner staged\n")
			git("add", "staged.go")
			before := git("status", "--porcelain")

			snap, err := Snapshot(t.Context(), SnapshotIn{Root: root})
			if err != nil {
				t.Fatal(err)
			}
			if now := git("status", "--porcelain"); now != before {
				t.Fatalf("snapshot changed the checkout:\n%s\nwas\n%s", now, before)
			}
			write("dirty.go", "owner edit\nworker edit\n")
			write("untracked.go", "worker rewrote\n")
			write("new.go", "worker file\n")
			if err := os.Remove(filepath.Join(root, "gone [1].go")); err != nil {
				t.Fatal(err)
			}
			write("peer.go", "peer edit\n")

			out, err := Settle(t.Context(), SettleIn{Root: root, StateDir: t.TempDir(), Suite: "s", Tree: snap.Tree, Verdict: verdict,
				ChangedFiles: []string{"dirty.go", filepath.Join(root, "untracked.go"), "./new.go", "gone [1].go", "never-touched.go"}})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"dirty.go": "owner edit\n", "untracked.go": "owner file\n", "new.go": "<absent>",
				"gone [1].go": "committed\n", "peer.go": "peer edit\n", "staged.go": "owner staged\n"}
			if verdict == "IMPROVED" {
				want["dirty.go"], want["untracked.go"] = "owner edit\nworker edit\n", "worker rewrote\n"
				want["new.go"], want["gone [1].go"] = "worker file\n", "<absent>"
			}
			for name, body := range want {
				if got := read(name); got != body {
					t.Errorf("%s = %q, want %q", name, got, body)
				}
			}
			if out.Kept != (verdict == "IMPROVED") {
				t.Errorf("kept = %v", out.Kept)
			}
			if out.Kept {
				return
			}
			if len(out.Reverted) != 4 || !slices.Equal(out.Left, []string{"peer.go"}) {
				t.Errorf("reverted %v, left %v", out.Reverted, out.Left)
			}
			patch, err := os.ReadFile(out.Patch)
			if err != nil || !strings.Contains(string(patch), "+worker edit") || strings.Contains(string(patch), "peer edit") {
				t.Errorf("patch %q: %v\n%s", out.Patch, err, patch)
			}
			git("apply", "--check", out.Patch)
		})
	}
}
