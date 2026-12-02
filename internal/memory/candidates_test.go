package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

const candidateRows = `{"id":"fc-a","evidence":["feedback/feedback-a.md","notes/note-c.md"],"repeats":1,"change":"Add a hook.","target":"unknown","kind":"hook","size":"small"}` + "\n" +
	`{"id":"fc-b","evidence":["feedback/feedback-b.md"],"repeats":3,"change":"Add a flag.","target":"internal/foo/a.go","kind":"verb","size":"medium"}`

func TestCandidateApproveAndClose(t *testing.T) {
	cfg, _ := isolatedConfig(t)
	t.Setenv(dreamChildEnv, "")
	for _, n := range []string{"feedback/feedback-a.md", "feedback/feedback-b.md", "notes/note-c.md"} {
		write(t, filepath.Join(paths.MemoryStoreDir(), filepath.FromSlash(n)), "x\n")
	}
	write(t, filepath.Join(cfg, "rules", "x.md"), "one\ntwo\n")
	path := filepath.Join(paths.MemoryStoreDir(), filepath.FromSlash(candidatesRel))
	write(t, path, "# C\n\n```jsonl\n"+candidateRows+"\n```\n")
	if err := EnsureBank(""); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if got := openCandidatesNotice(); got != "2 open feedback candidates" {
		t.Errorf("notice = %q", got)
	}
	if err := candidateAction(&out, ReviewOptions{Candidate: "fc-b", Enforced: "rules/x.md:2"}); err == nil {
		t.Error("enforced before approval was accepted")
	}
	for _, o := range []ReviewOptions{{Candidate: "fc-b", Approve: true}, {Candidate: "fc-b", Enforced: "rules/x.md:2"}} {
		if err := candidateAction(&out, o); err != nil {
			t.Fatalf("%+v: %v", o, err)
		}
	}
	if err := candidateAction(&out, ReviewOptions{Candidate: "fc-a", Enforced: "rules/x.md:9"}); err == nil {
		t.Error("a line past the end of the file was accepted")
	}
	got := mustRead(t, path)
	if !strings.Contains(got, `"status":"enforced","enforced_by":"rules/x.md:2"`) || !strings.Contains(got, strings.SplitN(candidateRows, "\n", 2)[0]) {
		t.Errorf("record not rewritten in place:\n%s", got)
	}
	if p := candidateProblems(); len(p) != 0 || openCandidatesNotice() != "1 open feedback candidate" {
		t.Errorf("problems %v, notice %q", p, openCandidatesNotice())
	}
	if err := candidateAction(&out, ReviewOptions{Candidate: "fc-zz"}); err != errNoCandidate {
		t.Errorf("unknown id: %v", err)
	}
	t.Setenv(dreamChildEnv, "1")
	if err := candidateAction(&out, ReviewOptions{Candidate: "fc-a", Approve: true}); err == nil {
		t.Error("a dream job approved a candidate")
	}
}

// A target with shell metacharacters fails validation, and the printed gate is a quoted clean package path.
func TestCandidateTargetNeverReachesShell(t *testing.T) {
	isolatedConfig(t)
	for _, target := range []string{"internal/x/$(touch /tmp/pwned).go", "internal/x;id", "internal/a b/c.go", "internal/x'y/z.go",
		"internal/`id`/z.go", "-internal/x.go", "internal/-rf/x.go", "internal/../x.go", "internal/x\ny/z.go"} {
		if problem := targetProblem(target); problem == "" || strings.Contains(problem, "touch") {
			t.Errorf("target %q: problem %q", target, problem)
		}
		if g := candidateGate(target); g != "" {
			t.Errorf("target %q: gate %q", target, g)
		}
	}
	if g := candidateGate("internal/foo/a.go"); targetProblem("internal/foo/a.go") != "" || !strings.HasSuffix(g, "go test ./internal/foo/...") {
		t.Errorf("plain target: gate %q", g)
	}
}

func TestCandidatePropose(t *testing.T) {
	isolatedConfig(t)
	write(t, filepath.Join(paths.MemoryStoreDir(), "feedback", "feedback-a.md"), "x\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), "notes", "note-c.md"), "x\n")
	if err := EnsureBank(""); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := strings.Cut(candidateRows, "\n")
	var out strings.Builder
	if err := proposeCandidate(&out, rec); err != nil {
		t.Fatal(err)
	}
	if err := proposeCandidate(&out, rec); err == nil {
		t.Error("a duplicate id was appended")
	}
	if err := proposeCandidate(&out, strings.Replace(rec, `"fc-a"`, `"fc-z","status":"approved"`, 1)); err == nil {
		t.Error("a proposal with a status was accepted")
	}
	if p := candidateProblems(); len(p) != 0 || openCandidatesNotice() != "1 open feedback candidate" {
		t.Errorf("problems %v, notice %q", p, openCandidatesNotice())
	}
}

// Target and evidence are resolved before the containment test; a symlink out of the store or an alias is refused.
func TestCandidatePathsResolveSymlinks(t *testing.T) {
	cfg, _ := isolatedConfig(t)
	outside := canonTemp(t, t.TempDir())
	write(t, filepath.Join(outside, "n.md"), "x\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), "feedback", "feedback-a.md"), "x\n")
	write(t, filepath.Join(paths.MemoryStoreDir(), "notes", "note-c.md"), "x\n")
	for _, l := range [][2]string{{outside, filepath.Join(cfg, "linkout")}, {outside, filepath.Join(paths.MemoryStoreDir(), "knowledge-out")},
		{filepath.Join(paths.MemoryStoreDir(), "feedback", "feedback-a.md"), filepath.Join(paths.MemoryStoreDir(), "feedback", "alias.md")},
		{filepath.Join(paths.MemoryStoreDir(), "feedback"), filepath.Join(paths.MemoryStoreDir(), "notes-alias")}} {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
	}
	for _, target := range []string{"linkout/x.md", "linkout/n.md", "memory/knowledge-out/new.md", "rules/new.md"} {
		got := targetProblem(target)
		if (target == "rules/new.md") != (got == "") {
			t.Errorf("target %s: problem %q", target, got)
		}
	}
	ev := func(e ...string) string {
		return strings.Join(evidenceProblems(candidate{Evidence: e, Repeats: 0}), "|")
	}
	if got := ev("feedback/feedback-a.md", "feedback/alias.md"); got == "" {
		t.Error("a symlinked evidence file was accepted as a second distinct file")
	}
	if got := ev("feedback/feedback-a.md", "notes/note-c.md"); got != "" {
		t.Errorf("two real files refused: %s", got)
	}
	if got := ev("notes-alias/feedback-a.md"); got == "" {
		t.Error("evidence outside feedback/ and notes/ accepted")
	}
	assertCandidateCaseAlias(t)
}

func assertCandidateCaseAlias(t *testing.T) {
	t.Helper()
	if upper := filepath.Join(paths.MemoryStoreDir(), "feedback", "FEEDBACK-A.md"); paths.FoldsCase {
		if _, err := os.Stat(upper); err == nil && len(evidenceProblems(candidate{Evidence: []string{"feedback/feedback-a.md", "feedback/FEEDBACK-A.md"}})) == 0 {
			t.Error("two spellings of one file counted as two")
		}
	}
}

// TestRewriteCandidateRefusesEditedMeanwhile pins that an owner edit between the read and the write stays.
func TestRewriteCandidateRefusesEditedMeanwhile(t *testing.T) {
	isolatedConfig(t)
	path := filepath.Join(paths.MemoryStoreDir(), filepath.FromSlash(candidatesRel))
	write(t, path, "# C\n\n```jsonl\n"+candidateRows+"\n```\n")
	if err := EnsureBank(""); err != nil {
		t.Fatal(err)
	}
	const hand = "# C\n\nhand edit\n"
	err := rewriteCandidate("fc-b", "approved", func(c *candidate) error {
		write(t, path, hand) // the owner edits after the read, before the write
		return approveEdit(c)
	})
	if err == nil {
		t.Error("a stale preimage was accepted without error")
	}
	if got := mustRead(t, path); got != hand {
		t.Errorf("the owner's edit was overwritten:\n%s", got)
	}
}

// WriteCandidates treats a missing file as no open candidates and an unreadable one as an error.
func TestWriteCandidatesUnreadableFile(t *testing.T) {
	isolatedConfig(t)
	var out strings.Builder
	if err := WriteCandidates(&out, false); err != nil || !strings.Contains(out.String(), "no open feedback candidates") {
		t.Errorf("missing file: err=%v out=%q", err, out.String())
	}
	path := filepath.Join(paths.MemoryStoreDir(), filepath.FromSlash(candidatesRel))
	if err := os.MkdirAll(path, 0o755); err != nil { // a directory where the file belongs cannot be read
		t.Fatal(err)
	}
	out.Reset()
	if err := WriteCandidates(&out, false); err == nil || out.Len() != 0 {
		t.Errorf("unreadable file: err=%v out=%q, want an error and no output", err, out.String())
	}
}
