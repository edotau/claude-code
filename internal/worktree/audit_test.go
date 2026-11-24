package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/hosttest"
	"github.com/edotau/claude-code/internal/paths"
)

func auditFixtureRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return dir, strings.TrimSpace(string(out))
}

// A started audit blocks a second start, then reports once when its exit file lands.
func TestAuditStartsOnceAndReportsOnce(t *testing.T) {
	old := auditCommand
	auditCommand = "echo ok"
	t.Cleanup(func() { auditCommand = old })
	main, sha := auditFixtureRepo(t)
	if line := StartAudit(main, sha); !strings.HasPrefix(line, "audit: started on "+ShortOID(sha)) {
		t.Fatalf("start = %q", line)
	}
	if line := StartAudit(main, sha); !strings.HasPrefix(line, "audit: already running") {
		t.Fatalf("second start = %q", line)
	}
	for deadline := time.Now().Add(10 * time.Second); !paths.FileExists(auditBase(sha)+".exit") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if got := AuditReports(); len(got) != 1 || !strings.Contains(got[0], "audit of "+ShortOID(sha)+" passed") {
		t.Fatalf("reports = %v", got)
	}
	if again := AuditReports(); len(again) != 0 {
		t.Fatalf("second report = %v", again)
	}
}

// The snapshot links the primary's .venv and its ignored .worktreeinclude paths, never a plain-untracked match.
func TestAuditSnapshotLinksVenv(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	old := auditCommand
	auditCommand = "test -L .venv && test -x .venv/bin/python && test -f assets/aa/x && test ! -e notes"
	t.Cleanup(func() { auditCommand = old })
	main, sha := auditFixtureRepo(t)
	for name, body := range map[string]string{".venv/bin/python": "", "assets/aa/x": "data", "notes/n": "wip",
		".gitignore": "assets/aa/\n", includeFile: "assets/\nnotes/\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(main, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(main, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	StartAudit(main, sha)
	for deadline := time.Now().Add(10 * time.Second); !paths.FileExists(auditBase(sha)+".exit") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if code, _, ok := readAuditExit(auditBase(sha) + ".exit"); !ok || code != 0 {
		log, _ := os.ReadFile(auditBase(sha) + ".log")
		t.Fatalf("audit exit = %d (ok %v), want 0; log:\n%s", code, ok, log)
	}
	if !paths.FileExists(filepath.Join(main, ".venv", "bin", "python")) {
		t.Fatal("snapshot cleanup removed the primary checkout's venv")
	}
	// the package shares one state dir: claim this report so later report tests see only their own
	AuditReports()
}

// A nonzero exit file reports FAILED with the log path.
func TestAuditReportsFailure(t *testing.T) {
	base := auditBase("fedcba9876543210")
	if err := os.MkdirAll(auditDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".json": `{"sha":"fedcba9876543210","log":"/l.log"}`, ".exit": "2 5\n"} {
		if err := os.WriteFile(base+name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := AuditReports(); len(got) != 1 || !strings.Contains(got[0], "FAILED (exit 2): /l.log") {
		t.Fatalf("failed report = %v (dir %s)", got, filepath.Dir(base))
	}
}

// A running audit whose log is older than the threshold reports hung once, with the log path.
func TestAuditReportsHung(t *testing.T) {
	old := auditHungAfter
	auditHungAfter = time.Minute
	t.Cleanup(func() { auditHungAfter = old })
	base := auditBase("0123456789abcdef")
	if err := os.MkdirAll(auditDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	log := base + ".log"
	if err := os.WriteFile(base+".json", []byte(`{"sha":"0123456789abcdef","log":"`+log+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(log, past, past); err != nil {
		t.Fatal(err)
	}
	if got := AuditReports(); len(got) != 1 || !strings.Contains(got[0], "hung") || !strings.Contains(got[0], log) {
		t.Fatalf("hung report = %v", got)
	}
	if again := AuditReports(); len(again) != 0 {
		t.Fatalf("second report = %v", again)
	}
}
