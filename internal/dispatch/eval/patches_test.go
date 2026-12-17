package eval

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodingMalformedHunkIsRepairableModelOutput(t *testing.T) {
	dir := patchRepository(t)
	patch := strings.Replace(simplePatch, "@@ -1 +1 @@", "@@ -1,2 +1,2 @@", 1)
	if _, err := responsePatch(patch, []string{"a.go"}); err != nil {
		t.Fatal(err)
	}
	_, err := applyCandidate(t.Context(), dir, codingSpecimen{Allowed: []string{"a.go"}}, patch)
	var rejected patchRejection
	if !errors.As(err, &rejected) {
		t.Fatalf("malformed model patch treated as infrastructure: %v", err)
	}
}

const simplePatch = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"

func TestCodingPatchRejectsEscapesAndUnsupportedEdits(t *testing.T) {
	for _, bad := range []string{
		strings.ReplaceAll(simplePatch, "a.go", "../escape"),
		strings.ReplaceAll(simplePatch, "a.go", "/tmp/escape"),
		strings.ReplaceAll(simplePatch, "a.go", ".git/config"),
		strings.Replace(simplePatch, "+++ b/a.go", "+++ b/other.go", 1),
		strings.Replace(simplePatch, "--- a/a.go", "--- /dev/null", 1),
		strings.Replace(simplePatch, "--- a/a.go", "old mode 100644\nnew mode 120000\n--- a/a.go", 1),
		strings.Replace(simplePatch, "--- a/a.go", "rename from a.go\nrename to other.go\n--- a/a.go", 1),
		simplePatch + simplePatch, simplePatch + "GIT binary patch\nliteral 4\n", simplePatch + "\x00",
	} {
		if _, err := responsePatch(bad, []string{"a.go"}); err == nil {
			t.Fatalf("unsafe patch accepted: %q", bad)
		}
	}
	for _, good := range []string{simplePatch, "```diff\n" + simplePatch + "```"} {
		if patch, err := responsePatch(good, []string{"a.go"}); err != nil || patch != simplePatch {
			t.Fatalf("valid patch rejected: %q %v", patch, err)
		}
	}
}

func patchRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "a.go"}, {"commit", "-qm", "Baseline"}} {
		if _, err := specimenGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCodingCandidateAppliedAndCommittedInIsolation(t *testing.T) {
	dir := patchRepository(t)
	s := codingSpecimen{Allowed: []string{"a.go"}}
	sha, err := applyCandidate(t.Context(), dir, s, simplePatch)
	if err != nil || len(sha) != 40 {
		t.Fatalf("candidate sha=%q err=%v", sha, err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "a.go"))
	if err != nil || string(body) != "new\n" {
		t.Fatalf("applied file: %q %v", body, err)
	}
	preserved, err := specimenGit(t.Context(), dir, "show", "--format=", "HEAD")
	if err != nil || !strings.Contains(preserved, "+new") || !strings.Contains(preserved, "-old") {
		t.Fatalf("candidate commit not preserved: %q %v", preserved, err)
	}
}

func TestCodingCandidateRejectsBadContextAndSymlinks(t *testing.T) {
	dir := patchRepository(t)
	s := codingSpecimen{Allowed: []string{"a.go"}}
	if _, err := applyCandidate(t.Context(), dir, s, strings.Replace(simplePatch, "-old", "-wrong", 1)); err == nil {
		t.Fatal("nonapplying patch accepted")
	}
	if err := os.Remove(filepath.Join(dir, "a.go")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "a.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := applyCandidate(t.Context(), dir, s, simplePatch); err == nil {
		t.Fatal("symlink accepted")
	}
	body, err := os.ReadFile(outside)
	if err != nil || string(body) != "old\n" {
		t.Fatalf("escaped temporary repository: %q %v", body, err)
	}
}

func TestCodingApplyDistinguishesInfrastructure(t *testing.T) {
	for _, tc := range []struct {
		exit      int
		rejection bool
	}{{1, true}, {-1, false}, {128, false}} {
		err := classifyApplyError(&specimenGitError{exit: tc.exit})
		_, rejected := err.(patchRejection)
		if rejected != tc.rejection {
			t.Fatalf("exit=%d rejected=%t", tc.exit, rejected)
		}
	}
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "a.go"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "parent")); err != nil {
		t.Fatal(err)
	}
	if err := regularCandidatePath(dir, "parent/a.go"); err == nil {
		t.Fatal("symlinked parent accepted")
	}
}
