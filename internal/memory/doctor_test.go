package memory

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestHookSignalsReport(t *testing.T) {
	tempConfig(t)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	var report bytes.Buffer
	writeHookSignals(&report, now)
	if report.Len() != 0 {
		t.Fatal("signals printed without telemetry")
	}
	dir := filepath.Join(paths.StateDir(), "hooks")
	rows := signalTestRows()
	for day := range 3 {
		file := "telemetry-" + now.AddDate(0, 0, -day).Format("20060102") + ".jsonl"
		write(t, filepath.Join(dir, file), rows)
	}
	file := filepath.Join(dir, "telemetry-20261118.jsonl")
	write(t, file, rows+"not-json\n"+`{"module":false}`+"\n"+`{"outcome":"dropped"}`+"\n")
	write(t, filepath.Join(dir, "telemetry-20261104.jsonl"), rows)
	writeHookSignals(&report, now)
	const want = `signals (since 2026-11-05):
  block: guard-a (gate) 72 (24.0%)
  block: guard-b (gate) 36 (12.0%)
  ask: confirm-a (gate) 27 (9.0%)
  ask: confirm-b (gate) 9 (3.0%)
  hand-backs: held 12, refused 12, passed 21; top refused: missing-id (handoff) 9
  rewrite: 15
  dropped: >=1 (cap markers)
`
	if got := report.String(); got != want {
		t.Errorf("signals output differs from allowlisted report:\n got: %q\nwant: %q", got, want)
	}
}

func signalTestRows() string {
	var rows strings.Builder
	for _, row := range []struct {
		module, rule, verdict string
		count                 int
	}{
		{"gate", "guard-a", "block", 24}, {"gate", "guard-b", "block", 12}, {"gate", "guard-c", "block", 2},
		{"gate", "confirm-a", "ask", 9}, {"gate", "confirm-b", "ask", 3}, {"gate", "", "", 50},
		{"handoff", "running", "held", 4}, {"handoff", "missing-id", "refused", 3},
		{"handoff", "duplicate", "refused", 1}, {"handoff", "receipt", "passed", 7},
		{"sanitizer", "rewrite-label", "rewrite", 5},
	} {
		line := fmt.Sprintf(`{"module":%q,"rule":%q,"verdict":%q,"outcome":"deny",`+
			`"t":"fake-time","event":"fake-event","ms":123456789,"sid":"fake-sid","tool":"fake-tool","future":"fake-future"}`+"\n",
			row.module, row.rule, row.verdict)
		rows.WriteString(string(bytes.Repeat([]byte(line), row.count)))
	}
	return rows.String()
}

// decisionLogOver writes n newest-first decisionLog.md entries, each with enough distinct tokens to stay distinct.
func decisionLogOver(t *testing.T, path string, n int) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# Decision Log\n")
	for i := n; i >= 1; i-- {
		fmt.Fprintf(&b, "\n## decision %02d\n\nrationale topic%d choice%d\n", i, i, i)
	}
	write(t, path, b.String())
}

func TestArchiveOverflowKeepsOldestInArchive(t *testing.T) {
	tempConfig(t)
	decisionLogOver(t, Path("decisionLog.md"), 80)

	n, err := archiveOverflow(time.Now())
	if err != nil || n == 0 {
		t.Fatalf("archived %d err %v", n, err)
	}
	kept, _ := os.ReadFile(Path("decisionLog.md"))
	if n := strings.Count(string(kept), "\n"); n > fileCaps["decisionLog.md"] {
		t.Errorf("local decisionLog still over cap: %d lines", n)
	}
	arch, err := os.ReadFile(archivePath("decisionLog.md", time.Now()))
	if err != nil || !strings.Contains(string(arch), "decision 01") {
		t.Errorf("oldest entry did not land in the archive: %v %q", err, arch)
	}
	if n2, err := archiveOverflow(time.Now()); err != nil || n2 != 0 {
		t.Errorf("second archive: n=%d err=%v, want a no-op", n2, err)
	}
}

func TestDoctorFlagsOversizedAndStale(t *testing.T) {
	tempConfig(t)
	decisionLogOver(t, filepath.Join(paths.MemoryStoreDir(), "decisionLog.md"), 80)
	old := time.Now().AddDate(0, 0, -(DefaultStaleDays + 1))
	if err := os.Chtimes(filepath.Join(paths.MemoryStoreDir(), "decisionLog.md"), old, old); err != nil {
		t.Fatal(err)
	}
	problems := doctor(paths.MemoryStoreDir(), DefaultStaleDays, time.Now())
	joined := strings.Join(problems, "\n")
	if !strings.Contains(joined, "decisionLog.md: over") {
		t.Errorf("want an over-cap finding, got %v", problems)
	}
	if !strings.Contains(joined, "stale") {
		t.Errorf("want a staleness finding, got %v", problems)
	}
}

func TestDoctorFlagsDetectedPlaceholder(t *testing.T) {
	placeholder := useCredentialPlaceholder(t)
	tempConfig(t)
	write(t, filepath.Join(paths.MemoryStoreDir(), "conventions.md"), "# C\n\n- value "+placeholder+" in here\n")
	problems := doctor(paths.MemoryStoreDir(), DefaultStaleDays, time.Now())
	if !strings.Contains(strings.Join(problems, "\n"), "possible credential") {
		t.Errorf("want a credential finding, got %v", problems)
	}
}

func TestWriteDoctorNoticeCachesFirstProblem(t *testing.T) {
	tempConfig(t)
	decisionLogOver(t, filepath.Join(paths.MemoryStoreDir(), "decisionLog.md"), 80)
	if err := cacheDoctorNotice(doctor(paths.MemoryStoreDir(), DefaultStaleDays, time.Now())); err != nil {
		t.Fatal(err)
	}
	notice := mustRead(t, doctorNoticePath())
	if !strings.Contains(notice, "decisionLog.md: over") {
		t.Errorf("notice %q", notice)
	}
	// A clean bank caches an EMPTY notice — distinct from no file at all.
	write(t, filepath.Join(paths.MemoryStoreDir(), "decisionLog.md"), "# D\n")
	if err := cacheDoctorNotice(doctor(paths.MemoryStoreDir(), DefaultStaleDays, time.Now())); err != nil {
		t.Fatal(err)
	}
	if notice := mustRead(t, doctorNoticePath()); notice != "" {
		t.Errorf("want an empty cached notice, got %q", notice)
	}
}

func TestCollectBankStatsAndTimeline(t *testing.T) {
	tempConfig(t)
	_ = writeUpdateResult("s1", updateResult{status: updateOK, time: time.Now(), bankUpdated: true})
	_ = writeUpdateResult("s2", updateResult{status: updateFailed, time: time.Now()})
	write(t, Path("sessionHistory.md"), "# H\n\n## 2026-01-02 — did work\n")

	s := collectBankStats()
	if s.updates != 2 || s.ok != 1 || s.failed != 1 || s.bankUpdated != 1 {
		t.Errorf("stats %+v", s)
	}
	report := s.report()
	if !strings.Contains(report, "success rate: 1/2") {
		t.Errorf("report %q", report)
	}

	entries, sessions, err := timelineBank(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("timeline entries %+v", entries)
	}
	if len(sessions) != 1 || !strings.Contains(sessions[0], "did work") {
		t.Errorf("timeline sessions %+v", sessions)
	}
}

func TestDoctorCachesUnreadableBankWarning(t *testing.T) {
	isolatedConfig(t)
	root := paths.MemoryStoreDir()
	if err := os.MkdirAll(filepath.Join(root, "conventions.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	problems := strings.Join(doctor(root, DefaultStaleDays, now), "\n")
	if !strings.Contains(problems, "conventions.md:") || !strings.Contains(problems, "unreadable") {
		t.Fatalf("doctor silently skipped an unreadable bank file: %q", problems)
	}
	if err := cacheDoctorNotice(doctor(root, DefaultStaleDays, now)); err != nil {
		t.Fatal(err)
	}
	notice := mustRead(t, doctorNoticePath())
	if !strings.Contains(notice, "conventions.md:") || !strings.Contains(notice, "unreadable") {
		t.Fatalf("cached healthy notice for an unreadable bank: %q", notice)
	}
}

// TestDoctorReadsEachBankFileOnce: one read per typed file feeds the cap, staleness and credential findings.
func TestDoctorReadsEachBankFileOnce(t *testing.T) {
	placeholder := useCredentialPlaceholder(t)
	isolatedConfig(t)
	root := repoRoot(t, "proj")
	if _, err := Init(); err != nil {
		t.Fatal(err)
	}
	write(t, Path("progress.md"), "# Progress\n\n- value "+placeholder+"\n")
	reads := countBankReads(t)
	got := doctor(root, DefaultStaleDays, time.Now())
	want := "home progress.md: possible credential-shaped value — scrub before promoting"
	if !slices.Contains(got, want) {
		t.Errorf("doctor = %q, want it to hold %q", got, want)
	}
	if len(reads) < len(bankFiles) {
		t.Fatalf("doctor read %d typed files, want %d: %v", len(reads), len(bankFiles), reads)
	}
	for p, n := range reads {
		if n != 1 {
			t.Errorf("doctor read %s %d times, want once", p, n)
		}
	}
}

// doctorNotice truncates by rune, never splitting a multi-byte character at the 200 boundary.
func TestDoctorNoticeTruncationPreservesUTF8(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if err := os.MkdirAll(paths.MemoryStateDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	notice := string(bytes.Repeat([]byte("!"), 196)) + "中" + "国" // 202 bytes: a byte cut at 200 splits "国"
	write(t, doctorNoticePath(), notice)
	got := doctorNotice()
	if !strings.HasPrefix(got, " memory review: ") {
		t.Fatalf("doctorNotice prefix not found: %q", got)
	}
	truncated := strings.TrimPrefix(strings.TrimSuffix(got, "."), " memory review: ")
	if !utf8.ValidString(truncated) {
		t.Errorf("truncated notice is invalid UTF-8: %q (bytes: %v)", truncated, []byte(truncated))
	}
	if len(truncated) > 300 {
		t.Errorf("truncation did not work: result is %d bytes", len(truncated))
	}
}

func TestDoctorNoticeDailyStamp(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	today := time.Date(2026, 11, 19, 23, 59, 0, 0, time.Local)
	tomorrow := today.Add(time.Minute)
	const first = "home progress.md: over 60 lines"
	const want = " memory review: " + first + " (+1 more)."
	if got := doctorNoticeAt(today); got != "" {
		t.Fatalf("no cached findings: got %q", got)
	}
	check := func(at time.Time, want string) {
		t.Helper()
		if got := doctorNoticeAt(at); got != want {
			t.Errorf("doctorNoticeAt(%s) = %q, want %q", at, got, want)
		}
	}
	for _, secondary := range []string{"home activeContext.md: over 80 lines", "home conventions.md: over 80 lines"} {
		if err := cacheDoctorNotice([]string{first, secondary}); err != nil {
			t.Fatal(err)
		}
		if got := doctorNotice(); got != want {
			t.Errorf("read-only preview = %q, want %q", got, want)
		}
		check(today, want)
		check(today, "")
	}
	check(tomorrow, want)
	check(tomorrow, "")
	if got := doctorNotice(); got != want {
		t.Errorf("read-only preview after stamping = %q, want %q", got, want)
	}
}

func TestFailedRefreshLeadsReviewAndTheNextSessionStartLine(t *testing.T) {
	runBank(t, func(t *testing.T) {
		decisionLogOver(t, Path("decisionLog.md"), 80) // a competing bank problem the notice must not show first
		if err := os.Mkdir(nativeIndex(), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := settleBankLocked(indexNow); !errors.Is(err, errIndexProblem) || !strings.Contains(err.Error(), "refused") {
			t.Fatalf("err = %v; a MEMORY.md that is not a regular file must refuse the refresh", err)
		}
		if doctorNotice() != " memory review: "+indexNotice+"." {
			t.Errorf("session-start line = %q; the failed settle alone must set the fixed index notice", doctorNotice())
		}
		problems := doctor("", DefaultStaleDays, time.Now())
		if len(problems) < 2 || !strings.HasPrefix(problems[0], errIndexProblem.Error()) || !strings.Contains(problems[0], "`claude-code memory index`") {
			t.Fatalf("problems = %q, want the refresh failure with its path-free advice first", problems)
		}
	})
}

func TestDoctorRoundTripRow(t *testing.T) {
	tempConfig(t)
	write(t, filepath.Join(paths.MemoryStoreDir(), "progress.md"), "# P\n\n- one\n")
	write(t, filepath.Join(paths.MemorySubDir("notes"), "n.md"), "---\nname: n\n---\nbody\n")
	if got := roundTripProblems(statBank()); len(got) != 0 {
		t.Fatalf("clean store: got %v, want none", got)
	}
}
