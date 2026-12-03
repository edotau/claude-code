package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
)

// auditFixtureRepo copies the shared template repo (no git spawn) and adds a Makefile; head is its commit sha.
func auditFixtureRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = gitRepo(t)
	hosttest.WriteRel(t, dir, "Makefile", "audit:\n\ttrue\n")
	return dir, readRef(t, dir, "refs/heads/main")
}

// A spooled audit blocks a second start of the same sha; with no worker it is not reported.
func TestAuditStartsOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Cleanup(SwapAuditCommand("echo ok"))
	t.Cleanup(SwapAuditSpawn(func() bool { return true }))
	main, sha := auditFixtureRepo(t)
	if line := startAudit(main, sha, "", "", false); !strings.HasPrefix(line, "audit: started on "+ShortOID(sha)) {
		t.Fatalf("start = %q", line)
	}
	if line := startAudit(main, sha, "", "", false); !strings.HasPrefix(line, "audit: already running") {
		t.Fatalf("second start = %q", line)
	}
	if items, err := ReadAuditSpool(AuditSpool()); err != nil || len(items) != 1 || items[0].SHA != sha {
		t.Fatalf("spool = %+v, %v", items, err)
	}
	if got := AuditReports(); len(got) != 0 {
		t.Fatalf("reports = %v", got)
	}
}

// A published nonzero row reports FAILED with the log path and its shared run, once.
func TestAuditReportsFailure(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	row := AuditRow{Repo: "/r", SHA: "fedcba9876543210", Queued: 1, State: AuditDone, Ended: time.Now().Unix(),
		Log: "/l.log", With: []string{"0123456789abcdef"}, Code: 2, Secs: 5}
	if err := WriteAuditSnapshot([]AuditRow{row}); err != nil {
		t.Fatal(err)
	}
	if got := AuditReports(); len(got) != 1 || !strings.HasSuffix(got[0], "FAILED (exit 2) in /r: /l.log — fix on main now"+runWith(row.With)) {
		t.Fatalf("failed report = %v", got)
	}
	if again := AuditReports(); len(again) != 0 {
		t.Fatalf("second report = %v", again)
	}
	// Publishing a new verdict invalidates the quiet stamp immediately.
	row2 := AuditRow{Repo: "/r", SHA: "1111111111111111", Queued: 2, State: AuditDone, Ended: time.Now().Unix(), Code: 0, Secs: 3}
	if err := WriteAuditSnapshot([]AuditRow{row, row2}); err != nil {
		t.Fatal(err)
	}
	if got := AuditReports(); len(got) != 1 || !strings.Contains(got[0], ShortOID(row2.SHA)) {
		t.Fatalf("report after new snapshot = %v", got)
	}
	if again := AuditReports(); len(again) != 0 {
		t.Fatalf("third report = %v", again)
	}
}

// A running row whose log is older than the threshold reports hung once; with no worker alive one spawns, once.
func TestAuditReportsHung(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	spawned := 0
	t.Cleanup(SwapAuditSpawn(func() bool { spawned++; return true }))
	old := auditHungAfter
	auditHungAfter = time.Minute
	t.Cleanup(func() { auditHungAfter = old })
	log := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(log, past, past); err != nil {
		t.Fatal(err)
	}
	row := AuditRow{SHA: "0123456789abcdef", Queued: time.Now().UnixNano(), State: AuditRunning, Log: log}
	if err := WriteAuditSnapshot([]AuditRow{row}); err != nil {
		t.Fatal(err)
	}
	if got := AuditReports(); len(got) != 1 || !strings.Contains(got[0], "hung") || !strings.Contains(got[0], log) {
		t.Fatalf("hung report = %v", got)
	}
	if again := AuditReports(); len(again) != 0 || spawned != 1 { // the second prompt is inside the cooldown
		t.Fatalf("second report = %v, spawned %d, want 1", again, spawned)
	}
}

// Once a head SHA has passed audit, startAudit skips re-enqueueing the same SHA.
func TestAuditSkipsAlreadyPassedHead(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Cleanup(SwapAuditCommand("echo ok"))
	t.Cleanup(SwapAuditSpawn(func() bool { return true }))
	main, sha := auditFixtureRepo(t)
	passed := AuditRow{State: AuditDone, RunHead: sha, Ended: time.Now().UnixNano()}
	passed.Repo, passed.SHA = main, sha
	if err := WriteAuditSnapshot([]AuditRow{passed}); err != nil {
		t.Fatal(err)
	}
	if line := startAudit(main, sha, "", "", false); !strings.HasPrefix(line, "audit: already running or passed on "+ShortOID(sha)) {
		t.Fatalf("start = %q", line)
	}
	if items, err := ReadAuditSpool(AuditSpool()); err != nil || len(items) != 0 {
		t.Fatalf("spool = %+v, %v; want nothing queued", items, err)
	}
}

const auditBenchRows = 500

// BenchmarkAuditReports500Done times steady prompt-time AuditReports over 500 already-reported done rows.
func BenchmarkAuditReports500Done(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	now := time.Now()
	rows := make([]AuditRow, auditBenchRows)
	for i := range rows {
		rows[i] = AuditRow{
			State:   AuditDone,
			Started: now.Unix() - int64(i)*60,
			Ended:   now.Unix() - int64(i)*60 + 10,
			Log:     fmt.Sprintf("/tmp/audit-%03d.log", i),
			Code:    0,
			Secs:    10,
		}
		rows[i].Repo, rows[i].SHA, rows[i].Queued = "/repo", fmt.Sprintf("%040x", i+1), now.Add(-time.Duration(i)*time.Minute).UnixNano()
	}
	if err := WriteAuditSnapshot(rows); err != nil {
		b.Fatal(err)
	}
	if got := AuditReports(); len(got) != auditBenchRows {
		b.Fatalf("warmup AuditReports = %d, want %d", len(got), auditBenchRows)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := AuditReports(); len(got) != 0 {
			b.Fatalf("steady AuditReports = %d, want 0", len(got))
		}
	}
}
