package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// embedIndex uses the profile it is handed, not a fresh session/pin lookup.
func TestEmbedIndexUsesTheResolvedProfile(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_PROFILE", "session")
	var opened string
	prev := openEmbedClient
	t.Cleanup(func() { openEmbedClient = prev })
	openEmbedClient = func(_ context.Context, profile, _ string) (*EmbedClient, error) {
		opened = profile
		return nil, errors.New("stub")
	}
	embedIndex(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, t.TempDir(), "resolved", false)
	if opened != "resolved" {
		t.Fatalf("embedIndex opened %q, want the profile it was given", opened)
	}
}

// referenceCalls finds the named procedure readers used by memory operations.
func referenceCalls(t *testing.T, memDir string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(memDir)
	if err != nil {
		t.Fatalf("read %s: %v", memDir, err)
	}
	callRe := regexp.MustCompile(`assets\.Memory([A-Za-z]+)Procedure\(\)`)
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(memDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range callRe.FindAllStringSubmatch(string(data), -1) {
			seen[m[1]] = true
		}
	}
	return seen
}

func TestProcedureReadersCoverMemoryOperations(t *testing.T) {
	seen := referenceCalls(t, ".")
	readers := map[string]func() string{"Init": assets.MemoryInitProcedure, "Update": assets.MemoryUpdateProcedure,
		"Dream": assets.MemoryDreamProcedure, "Review": assets.MemoryReviewProcedure, "Promote": assets.MemoryPromoteProcedure}
	for name, read := range readers {
		if !seen[name] || strings.TrimSpace(read()) == "" {
			t.Errorf("%s procedure lacks a real consumer or embedded text", name)
		}
	}
	if len(seen) != len(readers) {
		t.Errorf("procedure calls %v, want exactly %d named readers", seen, len(readers))
	}
}

// Given a cached notice naming a problem, When the problem is fixed and `memory index` settles, Then the cache clears.
func TestIndexRefreshesTheCachedDoctorNotice(t *testing.T) {
	tempConfig(t)
	prev := openEmbedClient
	t.Cleanup(func() { openEmbedClient = prev })
	openEmbedClient = func(context.Context, string, string) (*EmbedClient, error) { return nil, errors.New("stub") }
	decisionLog := filepath.Join(paths.MemoryStoreDir(), "decisionLog.md")
	decisionLogOver(t, decisionLog, 80)
	if err := cacheDoctorNotice(doctor(paths.MemoryStoreDir(), DefaultStaleDays, time.Now())); err != nil {
		t.Fatal(err)
	}
	write(t, decisionLog, "# D\n")
	if err := Index(&bytes.Buffer{}, &bytes.Buffer{}, IndexOptions{}); err != nil {
		t.Fatal(err)
	}
	if notice := mustRead(t, doctorNoticePath()); notice != "" {
		t.Errorf("cached notice after the fix and an index = %q, want it cleared", notice)
	}
}

// TestIndexSaysWhenThereIsNoStore: a repo without a bank dir gets a plain "no store" line, not "indexed <dir>".
func TestIndexSaysWhenThereIsNoStore(t *testing.T) {
	tempConfig(t)
	root := gitRepo(t, canonTemp(t, t.TempDir()), "bare")
	t.Chdir(root)
	var out bytes.Buffer
	if err := Index(&out, &bytes.Buffer{}, IndexOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "indexed ") || !strings.Contains(got, "no store") || !strings.Contains(got, "memory init") {
		t.Fatalf("index output = %q; want a no-store line naming `memory init`", got)
	}
}

func TestAppendReportLandsUnderTheBanksReports(t *testing.T) {
	prev := now
	now = func() time.Time { return time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { now = prev })
	runBank(t, func(t *testing.T) {
		got, err := appendReport("rev", ReportInput{Report: "# R\n", Decisions: []string{"d"}})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{paths.MemorySub("reports", "2026-11-08-rev.md"), paths.MemorySub("reports", "2026-11-08-decisions.md")}
		if !slices.Equal(got, want) {
			t.Fatalf("appendReport = %v, want %v", got, want)
		}
	})
}

func TestCheckpointCoversPendingSteward(t *testing.T) {
	tempConfig(t)
	now := time.Now()
	if err := markHandoff("session-full", now); err != nil {
		t.Fatal(err)
	}
	calls := stubSpawn(t, true)
	if !DispatchCheckpoint(UpdateRequest{SessionID: "session-full"}, true, now) || calls.Update.Load() != 0 {
		t.Fatalf("pending steward must cover checkpoint without spawning, got %d", calls.Update.Load())
	}
}

func TestStewardWaitRejectsPartialWrite(t *testing.T) {
	tempConfig(t)
	now := time.Now()
	session := "session-full"
	if err := markHandoff(session, now); err != nil {
		t.Fatal(err)
	}
	claim := takeHandoffBlock(session)
	write(t, stewardHandoffPath(session, now), "<!-- session: session-full -->\n## State\npartial")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if got := WaitStewardHandoff(ctx, session); got != "" {
		t.Fatalf("partial write released waiter: %s", got)
	}
	if err := completeHandoff(session, claim); err != nil {
		t.Fatal(err)
	}
	cleanHandoff(session, claim)
	if got := WaitStewardHandoff(context.Background(), session); got != stewardHandoffPath(session, now) {
		t.Fatalf("completed handoff not released: %s", got)
	}
}

func TestStewardRejectsCollidingSession(t *testing.T) {
	tempConfig(t)
	now := time.Now()
	write(t, handoffDoneMarker("12345678-mine"), "12345678-mine\n"+stewardHandoffPath("12345678-mine", now)+"\nrequest")
	write(t, stewardHandoffPath("12345678-mine", now), "<!-- session: 12345678-peer -->\npeer body")
	const budget = 9000
	if got := StewardHandoffBodyBudget("12345678-mine", now, budget); got != "" {
		t.Fatalf("injected colliding session: %s", got)
	}
}

func TestRtkMissWordDropsAttachedValues(t *testing.T) {
	for in, want := range map[string]string{"grep -ePAT x": "grep", "curl -uUSER:pw": "curl", "curl -sL u": "curl", "grep -n a": "grep -n", "x --k=v": "x", "ls --all": "ls --all"} {
		if got := rtkMissWord(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestReadDreamRtkFakeBinary(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho '{\"supported\":[{\"command\":\"grep -n /secret/path\",\"count\":7},{\"command\":\"head -c 5 f\",\"count\":2}]}'\n"
	if err := os.WriteFile(filepath.Join(dir, "rtk"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, err := readDreamRtk()
	if err != nil || len(got) != 2 || got[0].Command != "grep -n" || got[1].Command != "head -c" || got[0].Count != 7 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestQueueDreamBenchBoundsAndDedupes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Now().UTC()
	file := filepath.Join(paths.StateDir(), "bench", "queue.jsonl")
	seedDreamBenchQueue(t, file, now)
	if err := queueDreamBench(dreamBenchEntry{At: now, Source: "new", Module: "incoming"}); err != nil {
		t.Fatal(err)
	}
	if err := queueDreamBench(dreamBenchEntry{At: now.Add(time.Second), Source: "new", Module: "incoming", BeforeMS: 3}); err != nil {
		t.Fatal(err)
	}
	checkDreamBenchQueue(t, file)
}

func seedDreamBenchQueue(t *testing.T, file string, now time.Time) {
	t.Helper()
	var seed strings.Builder
	add := func(entry dreamBenchEntry) {
		data, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&seed, string(data))
	}
	add(dreamBenchEntry{At: now.Add(-15 * 24 * time.Hour), Source: "old", Module: "expired"})
	add(dreamBenchEntry{At: now.Add(-time.Hour), Source: "rotation", Module: "duplicate", BeforeMS: 1})
	add(dreamBenchEntry{At: now.Add(-time.Minute), Source: "rotation", Module: "duplicate", BeforeMS: 2})
	for i := range 205 {
		add(dreamBenchEntry{At: now.Add(time.Duration(i-206) * time.Minute), Source: "rotation", Pkg: fmt.Sprintf("pkg-%03d", i)})
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(seed.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkDreamBenchQueue(t *testing.T, file string) {
	t.Helper()
	counts, lines := dreamBenchQueueCounts(t, file)
	if lines != dreamBenchQueueLimit {
		t.Fatalf("queue has %d lines, want %d", lines, dreamBenchQueueLimit)
	}
	if counts["old\x00expired"] != 0 || counts["rotation\x00duplicate"] != 1 || counts["new\x00incoming"] != 1 {
		t.Errorf("queue keys = %v", counts)
	}
	if counts["rotation\x00pkg-000"] != 0 || counts["rotation\x00pkg-204"] != 1 {
		t.Errorf("cap kept wrong rows: oldest=%d newest=%d", counts["rotation\x00pkg-000"], counts["rotation\x00pkg-204"])
	}
}

func dreamBenchQueueCounts(t *testing.T, file string) (map[string]int, int) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	counts := map[string]int{}
	for _, line := range lines {
		var entry dreamBenchEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		counts[dreamBenchQueueKey(entry)]++
		if entry.Source == "rotation" && entry.Module == "duplicate" && entry.BeforeMS != 2 {
			t.Errorf("kept older duplicate: %+v", entry)
		}
		if entry.Source == "new" && entry.BeforeMS != 3 {
			t.Errorf("kept older incoming entry: %+v", entry)
		}
	}
	return counts, len(lines)
}

func TestDreamP95Windows(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                  string
		after, recent         float64
		beforeRuns, afterRuns int
		recentRuns            int
		flag                  bool
	}{
		{"regression", 12.01, 12.01, 200, 200, 20, true},
		{"exactly twenty percent", 12, 12, 200, 200, 20, false},
		{"too few before", 50, 50, 199, 200, 20, false},
		{"too few after", 50, 50, 200, 199, 20, false},
		{"fixed in the last day", 50, 10, 200, 200, 20, false},
		{"quiet in the last day", 50, 50, 200, 200, 19, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeDreamP95Rows(t, dir, now, tc.after, tc.recent, tc.beforeRuns, tc.afterRuns, tc.recentRuns)
			flags, err := readDreamP95(dir, now)
			if err != nil {
				t.Fatal(err)
			}
			var want []dreamBenchEntry
			if tc.flag {
				want = []dreamBenchEntry{{At: now, Source: "dream-p95", Module: "memory-start", Pkg: "internal/hooks/memhook", BeforeMS: 10, AfterMS: tc.after}}
			}
			if !reflect.DeepEqual(flags, want) {
				t.Fatalf("flags = %+v, want %+v", flags, want)
			}
		})
	}
}

// writeDreamP95Rows puts recentRuns of the afterRuns in the last day at recent ms.
func writeDreamP95Rows(t *testing.T, dir string, now time.Time, after, recent float64, beforeRuns, afterRuns, recentRuns int) {
	t.Helper()
	for _, w := range []struct {
		at   time.Time
		ms   float64
		runs int
	}{
		{now.Add(-2 * dreamP95Window), 10, beforeRuns}, {now.Add(-dreamP95Window), after, afterRuns - recentRuns},
		{now.Add(-13 * time.Hour), recent, recentRuns}, // the day before now's file, which the outside rows own
	} {
		var rows strings.Builder
		for i := range w.runs {
			ms := w.ms
			if i >= w.runs-w.runs/20 {
				ms = 10000
			}
			fmt.Fprintf(&rows, "{\"t\":%q,\"module\":\"memory-start\",\"ms\":%g}\n", w.at.Format(time.RFC3339), ms)
		}
		fmt.Fprintf(&rows, "{\"t\":%q,\"module\":\"memory-start\",\"ms\":99999,\"sid\":\"livechec\"}\n", w.at.Format(time.RFC3339))
		write(t, filepath.Join(dir, "telemetry-"+w.at.Format("20060102")+".jsonl"), rows.String())
	}
	var outside strings.Builder
	for range 200 {
		for _, at := range []time.Time{now.Add(-2*dreamP95Window - time.Nanosecond), now, now.Add(time.Hour)} {
			row := dreamHookRow{T: at, Module: "memory-start", MS: &after}
			data, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&outside, string(data))
		}
	}
	write(t, filepath.Join(dir, "telemetry-"+now.Format("20060102")+".jsonl"), outside.String())
}

func TestDreamBenchRotationOrder(t *testing.T) {
	ranking := []string{"internal/a", "internal/b", "internal/c", "internal/d", "internal/e"}
	file := filepath.Join(t.TempDir(), "rotation.json")
	state := dreamBenchState{RankedAt: time.Now().UTC(), Ranking: slices.Clone(ranking)}
	for _, want := range [][]string{{"internal/a", "internal/b"}, {"internal/c", "internal/d"}, {"internal/e", "internal/a"}} {
		got := nextDreamBenchPackages(state.Ranking, state.Last)
		if !slices.Equal(got, want) {
			t.Fatalf("after %q: got %v, want %v", state.Last, got, want)
		}
		state.Last = got[len(got)-1]
		if err := saveDreamBenchState(file, state); err != nil {
			t.Fatal(err)
		}
		loaded, err := readDreamBenchState(file)
		if err != nil || !reflect.DeepEqual(loaded, state) {
			t.Fatalf("rotation reload = %+v, %v; want %+v", loaded, err, state)
		}
		state = loaded
	}
	for _, tc := range []struct {
		ranking []string
		last    string
		want    []string
	}{
		{nil, "", nil}, {[]string{"one"}, "one", []string{"one"}},
		{ranking, "removed", ranking[:2]}, {[]string{"internal/c", "internal/b", "internal/a"}, "internal/b", []string{"internal/a", "internal/c"}},
	} {
		if got := nextDreamBenchPackages(tc.ranking, tc.last); !slices.Equal(got, tc.want) {
			t.Fatalf("next(%v, %q) = %v, want %v", tc.ranking, tc.last, got, tc.want)
		}
	}
	if !slices.Equal(state.Ranking, ranking) {
		t.Fatalf("ranking mutated: %v", state.Ranking)
	}
}

func TestP95ReportsFailure(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	hooks := filepath.Join(cfg, "state", "harness", "hooks")
	for _, w := range []struct {
		age time.Duration
		ms  float64
	}{{10 * 24 * time.Hour, 10}, {time.Hour, 20}} { // the slow rows sit in the last day, or nothing is filed
		at := time.Now().Add(-w.age)
		var rows strings.Builder
		for range dreamP95MinRuns {
			fmt.Fprintf(&rows, "{\"t\":%q,\"module\":\"memory-start\",\"ms\":%g}\n", at.Format(time.RFC3339), w.ms)
		}
		write(t, filepath.Join(hooks, "telemetry-"+at.Format("20060102")+".jsonl"), rows.String())
	}
	var kind, subject string
	prev := ReportFailure
	t.Cleanup(func() { ReportFailure = prev })
	ReportFailure = func(k, s, _ string) error { kind, subject = k, s; return nil }
	dreamPerformance(io.Discard)
	if kind != "hook_p95" || subject != "memory-start" {
		t.Fatalf("reported %q %q, want hook_p95 memory-start", kind, subject)
	}
}
