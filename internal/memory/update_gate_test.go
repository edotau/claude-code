package memory

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// runGate is the update hooks' path minus the hook layer: session root, Updatable, then UpdateIfNew.
func runGate(session, tr, cwd, trigger string) gateResult {
	if !Updatable(session, tr) {
		return gateResult{}
	}
	return UpdateIfNew(UpdateRequest{SessionID: session, Transcript: tr, CWD: SessionRoot(session, cwd)}, trigger, time.Now())
}

// gateRun drives the Stop / SessionEnd gates against one transcript with the detached spawn stubbed.
type gateRun struct {
	t     *testing.T
	tr    string
	cwd   string
	calls *atomic.Int64
}

func newGateRun(t *testing.T) *gateRun {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	return &gateRun{t: t, tr: filepath.Join(t.TempDir(), "t.jsonl"), cwd: t.TempDir(), calls: &stubSpawn(t, true).Update}
}

func (u *gateRun) stop() gateResult { return runGate("s1", u.tr, u.cwd, TriggerStop) }

func (u *gateRun) end() { runGate("s1", u.tr, u.cwd, TriggerSessionEnd) }

// wantSpawns fails the test unless exactly want detached updates have been dispatched so far.
func (u *gateRun) wantSpawns(want int64, msg string) {
	u.t.Helper()
	if got := u.calls.Load(); got != want {
		u.t.Errorf("%s: calls=%d, want %d", msg, got, want)
	}
}

// A subagent's own agent-*.jsonl edits count toward the parent session and arm the Stop gate.
func TestCountEditsIncludesSubagentEdits(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 1)
	subDir := filepath.Join(strings.TrimSuffix(tr, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hosttest.WriteEdits(t, filepath.Join(subDir, "agent-a.jsonl"), 2)

	if got := countEdits(tr, countPath("sub-session")); got != 3 {
		t.Fatalf("countEdits = %d, want 3 (1 main edit + 2 subagent edits)", got)
	}

	cwd := t.TempDir()
	calls := &stubSpawn(t, true).Update
	if g := runGate("sub-session", tr, cwd, TriggerStop); g.Blocked || calls.Load() != 1 {
		t.Fatalf("subagent edits must arm the update gate: gate=%+v calls=%d", g, calls.Load())
	}
}

func TestSessionUpdateTriggerAndReupdate(t *testing.T) {
	u := newGateRun(t)

	hosttest.WriteEdits(t, u.tr, 2)
	if u.stop().Blocked {
		t.Error("under the edit floor must proceed")
	}
	u.wantSpawns(0, "under the edit floor must not spawn")
	hosttest.WriteEdits(t, u.tr, 3)
	if u.stop().Blocked {
		t.Error("3 edits must proceed")
	}
	u.wantSpawns(1, "3 edits must spawn once")
	hosttest.WriteEdits(t, u.tr, 20)
	u.stop()
	u.wantSpawns(1, "re-update inside the cooldown")
	stamp := stampPath("s1")
	writeStamp(stamp, time.Now().Add(-16*time.Minute), "bg", 3)
	hosttest.WriteEdits(t, u.tr, 12)
	u.stop()
	u.wantSpawns(1, "re-update with fewer than 10 new edits")
	hosttest.WriteEdits(t, u.tr, 13)
	u.stop()
	u.wantSpawns(2, "10 new edits after the cooldown must re-update")
	if st, _ := readStamp(stamp); st.state != "bg" || st.edits != 13 {
		t.Errorf("stamp %+v", st)
	}

	// SessionEnd: nothing new since the last dispatch → no spawn; new edits → final update.
	u.end()
	u.wantSpawns(2, "session end with no new edits spawned")
	hosttest.WriteEdits(t, u.tr, 14)
	u.end()
	u.wantSpawns(3, "session end with new edits must spawn")

	t.Setenv(UpdateChildEnv, "1")
	_ = os.Remove(stamp)
	u.stop()
	u.wantSpawns(3, "an update child must never spawn another")
}

func TestSessionUpdateSpawnFailureBlocksThrice(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	cwd := filepath.Join(t.TempDir(), "proj")
	hosttest.WriteEdits(t, tr, 5)
	calls := &stubSpawn(t, false).Update
	blocks, spawns := []bool{}, []int64{}
	for range 5 {
		g := runGate("s1", tr, cwd, TriggerStop)
		blocks, spawns = append(blocks, g.Blocked), append(spawns, calls.Load())
	}
	if fmt.Sprint(blocks) != fmt.Sprint([]bool{true, true, true, false, false}) {
		t.Errorf("blocks %v", blocks)
	}
	if fmt.Sprint(spawns) != fmt.Sprint([]int64{1, 2, 3, 3, 3}) {
		t.Errorf("cumulative spawns %v: each noted Stop retries once, none past the cap", spawns)
	}

	// Evidence releases the gate: a bank write after the stamp.
	_ = os.Remove(stampPath("s1"))
	runGate("s1", tr, cwd, TriggerStop)
	writeStamp(stampPath("s1"), time.Now().Add(-time.Minute), "1", 5)
	if _, err := Init(); err != nil {
		t.Fatal(err)
	}
	if g := runGate("s1", tr, cwd, TriggerStop); g.Blocked {
		t.Error("a bank write after the prompt must release the gate")
	}
}

// A compaction dispatches only uncovered edits, never blocks, and never re-dispatches covered ones.
func TestPreCompactUpdatesOnlyUncoveredEdits(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	cwd := t.TempDir()
	calls := &stubSpawn(t, true).Update
	run := func() bool { return runGate("s1", tr, cwd, TriggerPreCompact).Blocked }

	hosttest.WriteEdits(t, tr, 0)
	if run() || calls.Load() != 0 {
		t.Fatal("no edits must not spawn")
	}
	hosttest.WriteEdits(t, tr, 1) // below the Stop floor: a compaction still checkpoints it
	if run() || calls.Load() != 1 {
		t.Fatalf("uncovered edit must spawn once, calls=%d", calls.Load())
	}
	if run(); calls.Load() != 1 {
		t.Error("covered edits re-dispatched")
	}
	hosttest.WriteEdits(t, tr, 4)
	if run(); calls.Load() != 2 {
		t.Errorf("new edits after the stamp must spawn again, calls=%d", calls.Load())
	}
}

// New user turns past the stamp re-update at pre-compact and session end; nothing new never re-updates.
func TestPreCompactAndSessionEndUpdateNewUserTurns(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	cwd := t.TempDir()
	calls := &stubSpawn(t, true).Update
	gate := func(trigger string) { runGate("s1", tr, cwd, trigger) }

	hosttest.WriteEdits(t, tr, 3)
	if gate(TriggerPreCompact); calls.Load() != 1 {
		t.Fatalf("3 edits must spawn at pre-compact, calls=%d", calls.Load())
	}
	appendUserTurns(t, tr, 4) // the only new work since the stamp: 4 turns = 2 work units
	if gate(TriggerPreCompact); calls.Load() != 2 {
		t.Fatalf("new user turns since the stamp must spawn, calls=%d", calls.Load())
	}
	if gate(TriggerSessionEnd); calls.Load() != 2 {
		t.Error("no new work since the stamp must not re-update")
	}
	appendUserTurns(t, tr, 2)
	if gate(TriggerSessionEnd); calls.Load() != 3 {
		t.Errorf("2 new turns (1 work unit) past the stamp must spawn, calls=%d", calls.Load())
	}
	if gate(TriggerSessionEnd); calls.Load() != 3 {
		t.Error("session end with nothing new re-updated")
	}
}

func TestSessionUpdateUnwritableStampFailsOpen(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	cwd := filepath.Join(t.TempDir(), "proj")
	hosttest.WriteEdits(t, tr, 5)
	stubSpawn(t, false)
	if err := os.MkdirAll(filepath.Join(stampPath("s1"), "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	stderr := captureStderr(t) // the expected write failure goes to os.Stderr and must not litter the package output
	if g := runGate("s1", tr, cwd, TriggerStop); g.Blocked || !g.FailedOpen {
		t.Errorf("an unwritable stamp cannot count blocks, so Stop must fail open; got %+v", g)
	}
	if got := stderr(); !strings.Contains(got, "session-update: write stamp") {
		t.Errorf("the failed stamp write was not reported on stderr: %q", got)
	}
}

func appendUserTurns(t *testing.T, path string, n int) {
	t.Helper()
	line := `{"type":"user","message":{"content":"ship it"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat(line, n)); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// statSize returns path's current size, failing the test when it cannot be stat'ed.
func statSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// subagentEdits trusts the cached count while the summed subagent size is unchanged and rescans once it grows.
func TestCountSubagentEditsCachesUnchangedSizeRecountsGrowth(t *testing.T) {
	dir := t.TempDir()
	tr := filepath.Join(dir, "t.jsonl")
	subDir := filepath.Join(strings.TrimSuffix(tr, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(subDir, "agent-a.jsonl")
	hosttest.WriteEdits(t, agent, 2)
	size := statSize(t, agent)

	edits, bytes := subagentEdits(tr, 0, 0, true)
	if edits != 2 || bytes != size {
		t.Fatalf("initial scan = (%d,%d), want (2,%d)", edits, bytes, size)
	}

	// A wrong cached count with the SAME size must come back as-is: proof the rescan was skipped, not repeated.
	edits2, bytes2 := subagentEdits(tr, size, 999, true)
	if edits2 != 999 || bytes2 != size {
		t.Fatalf("unchanged size must skip the rescan: got (%d,%d), want (999,%d)", edits2, bytes2, size)
	}

	hosttest.WriteEdits(t, agent, 5) // grows the file: the cached size no longer matches
	size2 := statSize(t, agent)
	if size2 == size {
		t.Fatal("test setup: file did not grow")
	}
	edits3, bytes3 := subagentEdits(tr, size, 999, true)
	if edits3 != 5 || bytes3 != size2 {
		t.Fatalf("grown file must be rescanned: got (%d,%d), want (5,%d)", edits3, bytes3, size2)
	}
}

// subagentFixture returns a fresh session transcript path + its subagents dir, created on disk.
func subagentFixture(t *testing.T) (tr, subDir string) {
	t.Helper()
	dir := t.TempDir()
	tr = filepath.Join(dir, "t.jsonl")
	subDir = filepath.Join(strings.TrimSuffix(tr, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return tr, subDir
}

// Two concurrent counts of one growth serialize on the sidecar lock: counted once, one final offset.
func TestCountSubagentEditsConcurrentCallsCountOnce(t *testing.T) {
	tr, subDir := subagentFixture(t)
	a := filepath.Join(subDir, "agent-a.jsonl")
	hosttest.WriteEdits(t, a, 2)

	edits0, bytes0 := subagentEdits(tr, 0, 0, true)
	if edits0 != 2 {
		t.Fatalf("seed scan edits = %d, want 2", edits0)
	}

	hosttest.WriteEdits(t, a, 7) // grows past the cached size: both goroutines will try the lock
	fi, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	results := make([]struct {
		edits int
		bytes int64
	}, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e, b := subagentEdits(tr, bytes0, edits0, true)
			results[i] = struct {
				edits int
				bytes int64
			}{e, b}
		}(i)
	}
	wg.Wait()

	for i, r := range results {
		if r.edits != 7 || r.bytes != fi.Size() {
			t.Errorf("goroutine %d = (%d,%d), want (7,%d) — the race must not double- or under-count", i, r.edits, r.bytes, fi.Size())
		}
	}
	got := readSidecar(sidecarPath(subDir))
	if got[a].Edits != 7 || got[a].Offset != fi.Size() {
		t.Fatalf("sidecar after concurrent calls = %+v, want 7 edits at offset %d (one writer, consistent offset)", got[a], fi.Size())
	}
}

// With the sidecar lock held elsewhere subagentEdits returns the cached totals, writes nothing and never hangs.
func TestCountSubagentEditsLockHeldElsewhereReturnsCachedWithoutWriting(t *testing.T) {
	oldWait := sidecarLockWait
	sidecarLockWait = 100 * time.Millisecond
	t.Cleanup(func() { sidecarLockWait = oldWait })
	tr, subDir := subagentFixture(t)
	a := filepath.Join(subDir, "agent-a.jsonl")
	hosttest.WriteEdits(t, a, 2)
	edits0, bytes0 := subagentEdits(tr, 0, 0, true)
	before := readSidecar(sidecarPath(subDir))

	hosttest.WriteEdits(t, a, 9) // grows past the cached size: subagentEdits must attempt the lock

	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		paths.WithFileLock(sidecarPath(subDir), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)

	start := time.Now()
	edits, bytes := subagentEdits(tr, bytes0, edits0, true)
	elapsed := time.Since(start)

	// Busy lock keeps both cached totals: new bytes against stale edits would skip the recount forever.
	if edits != edits0 || bytes != bytes0 {
		t.Fatalf("lock held elsewhere: subagentEdits = (%d,%d), want (%d,%d)", edits, bytes, edits0, bytes0)
	}
	if elapsed > time.Second {
		t.Fatalf("subagentEdits took %s waiting on a held lock, want it to give up near its %s wait", elapsed, sidecarLockWait)
	}
	after := readSidecar(sidecarPath(subDir))
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("sidecar written while the lock was held elsewhere: before=%+v after=%+v", before, after)
	}
}

// Regression: a filepath.Glob result must reach the count, never be swallowed into an empty file list.
func TestCountSubagentEditsHandlesGlobError(t *testing.T) {
	// Create a transcript path with no subagents dir — Glob will return no matches (ok state).
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 1)

	// No subagents dir exists — Glob should handle this gracefully.
	edits, bytes := subagentEdits(tr, 0, 0, true)
	if edits != 0 || bytes != 0 {
		t.Errorf("subagentEdits with no subagents dir = (%d, %d), want (0, 0)", edits, bytes)
	}

	// Now create a subagents dir with agent files.
	subDir := filepath.Join(strings.TrimSuffix(tr, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hosttest.WriteEdits(t, filepath.Join(subDir, "agent-a.jsonl"), 3)

	edits2, _ := subagentEdits(tr, 0, 0, true)
	if edits2 != 3 {
		t.Errorf("subagentEdits after adding agent files = %d, want 3", edits2)
	}
}

func BenchmarkCountWork(b *testing.B) {
	for _, mib := range []int{5, 20} {
		for _, state := range []string{"initial", "unchanged", "appended"} {
			b.Run(fmt.Sprintf("%dMiB/%s", mib, state), func(b *testing.B) {
				benchCountWorkState(b, mib, state)
			})
		}
	}
}

func benchCountWorkState(b *testing.B, mib int, state string) {
	b.Helper()
	tr, cache, seed, want := countWorkBenchFixture(b, mib, state)
	b.ReportAllocs()
	for b.Loop() {
		if state != "unchanged" {
			b.StopTimer()
			if err := os.WriteFile(cache, seed, 0o600); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
		if got := countWork(tr, cache, true); got != want {
			b.Fatalf("countWork = %d, want %d", got, want)
		}
	}
	cs, ok := readCountState(cache)
	info, err := os.Stat(tr)
	if err != nil {
		b.Fatal(err)
	}
	if !ok || cs.offset != info.Size() || cs.edits != want/2 || cs.turns != want {
		b.Fatalf("persisted state = %+v, valid=%v, want offset=%d work=%d", cs, ok, info.Size(), want)
	}
}

func countWorkBenchFixture(b *testing.B, mib int, state string) (tr, cache string, seed []byte, want int) {
	b.Helper()
	const blockSize = 4096
	edit := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{}}]}}` + "\n"
	user := `{"type":"user","message":{"content":"continue"}}` + "\n"
	text := `{"type":"assistant","message":{"content":"%s"}}` + "\n"
	block := edit + user + user + fmt.Sprintf(text, strings.Repeat("x", blockSize-len(edit)-2*len(user)-len(text)+2))
	blocks := (mib << 20) / blockSize
	cached := blocks
	if state == "initial" {
		cached = 0
	}
	if state == "appended" {
		blocks++
	}
	dir := b.TempDir()
	tr, cache = filepath.Join(dir, "session.jsonl"), filepath.Join(dir, "count")
	if err := os.WriteFile(tr, []byte(strings.Repeat(block, blocks)), 0o600); err != nil {
		b.Fatal(err)
	}
	seed = fmt.Appendf(nil, "%d|%d|0:0|%d", cached, cached*blockSize, cached*2)
	if err := os.WriteFile(cache, seed, 0o600); err != nil {
		b.Fatal(err)
	}
	return tr, cache, seed, blocks * 2
}

func TestUpdatableFalseInDispatchedLeaf(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(tr, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(proc.DispatchIDEnv, "")
	if !Updatable("ses_leaf", tr) {
		t.Fatal("not updatable outside a dispatch")
	}
	t.Setenv(proc.DispatchIDEnv, "disp_1")
	if Updatable("ses_leaf", tr) {
		t.Fatal("updatable inside a dispatched leaf")
	}
}

const goodBatch = `{"ops":[{"op":"add","target":"progress","section":"Known Issues","text":"placed by the fallback"}]}`

func fakeCodeMode(t *testing.T, answer string) *int {
	t.Helper()
	calls := 0
	old := CodeModeRun
	CodeModeRun = func(_ context.Context, _, _, _, _ string) (string, string, error) {
		calls++
		return answer, "fake-pi", nil
	}
	t.Cleanup(func() { CodeModeRun = old })
	return &calls
}

func TestTypedWriteFallsBackToCodeModeOnce(t *testing.T) {
	isolatedConfig(t)
	initStore(t)
	calls := fakeCodeMode(t, goodBatch)
	var fb CodeFallback
	if ans, who, err := fb.Run(context.Background(), "p", t.TempDir(), BatchSchema()); err != nil || who != "fake-pi" || ans != goodBatch {
		t.Fatalf("first run = %q, %q, %v", ans, who, err)
	}
	if _, _, err := fb.Run(context.Background(), "p", t.TempDir(), BatchSchema()); err == nil || *calls != 1 {
		t.Fatalf("second run err = %v after %d dispatches, want a refusal after 1", err, *calls)
	}
	bad := fakeCodeMode(t, `{"ops":[{"op":"nope"}]}`)
	if _, _, err := new(CodeFallback).Run(context.Background(), "p", t.TempDir(), BatchSchema()); err == nil || *bad != 1 {
		t.Fatalf("an invalid answer must be refused (err %v)", err)
	}
}

// standInStoreCopy swaps the git clone for a temp dir, for tests whose store is not a repo.
func standInStoreCopy(t *testing.T) {
	t.Helper()
	old := StoreCopy
	StoreCopy = func(context.Context) (string, func(), error) { return t.TempDir(), func() {}, nil }
	t.Cleanup(func() { StoreCopy = old })
}

func stubWatcher(t *testing.T, ok bool) *[][]string {
	t.Helper()
	var calls [][]string
	orig := spawn.watcher
	spawn.watcher = func(args []string, _ string) bool { calls = append(calls, args); return ok }
	t.Cleanup(func() { spawn.watcher = orig })
	return &calls
}

// A subagent transcript newer than the main one keeps the session live for the watcher.
func TestNewestActivityNewerSubagentFileWins(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	write(t, tr, "{}\n")
	subDir := filepath.Join(strings.TrimSuffix(tr, ".jsonl"), "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(subDir, "agent-a.jsonl")
	write(t, agent, "{}\n")
	mainMtime := time.Now().Add(-time.Hour)
	newer := time.Now()
	if err := os.Chtimes(agent, newer, newer); err != nil {
		t.Fatal(err)
	}
	got := newestActivity(tr, mainMtime)
	if !got.After(mainMtime) {
		t.Fatalf("newestActivity = %v, want it to pick up the newer subagent file's mtime (after %v)", got, mainMtime)
	}
}

// A quiet transcript with uncovered work dispatches once; covered work stays quiet.
func TestIdleUpdateOnceDispatchesUncoveredWork(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 9)
	calls := &stubSpawn(t, true).Update
	writeStamp(stampPath("idle"), time.Now().Add(-time.Hour), "bg", 4) // a checkpoint covered 4 of the 9

	if !idleDispatched(tr, "idle") || calls.Load() != 1 {
		t.Fatalf("5 uncovered edits on a quiet transcript must dispatch the final update (calls=%d)", calls.Load())
	}
	if st, _ := readStamp(stampPath("idle")); st.state != "bg" || st.edits != 9 {
		t.Errorf("stamp after the idle update = %+v, want bg covering all 9 edits", st)
	}
	if idleDispatched(tr, "idle") || calls.Load() != 1 {
		t.Error("a second pass with everything covered must not dispatch again")
	}
	hosttest.WriteEdits(t, tr, 2)
	_ = os.Remove(stampPath("idle"))
	if idleDispatched(tr, "idle") {
		t.Error("under the edit floor must not dispatch")
	}
	var note bytes.Buffer
	hosttest.WriteEdits(t, tr, 5)
	stubSpawn(t, false)
	if _, failed := idleUpdateOnce(tr, filepath.Dir(tr), "idle2", &note); !failed || !strings.Contains(note.String(), "not spawned") {
		t.Errorf("a failed spawn must be noted and flagged for retry: failed=%v %q", failed, note.String())
	}
}

// The Stop gate claims one watcher per session at its first dispatch — never a second.
func TestSessionUpdateSpawnsOneIdleWatcherPerSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(UpdateChildEnv, "")
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	cwd := t.TempDir()
	hosttest.WriteEdits(t, tr, 6)
	stubSpawn(t, true)
	watches := stubWatcher(t, true)
	run := func() { UpdateIfNew(UpdateRequest{SessionID: "s1", Transcript: tr, CWD: cwd}, TriggerStop, time.Now()) }

	run()
	writeStamp(stampPath("s1"), time.Now().Add(-time.Hour), "bg", 6)
	hosttest.WriteEdits(t, tr, 20) // a re-arm dispatch of the same session
	run()
	if len(*watches) != 1 {
		t.Fatalf("watcher spawned %d times, want exactly once: %v", len(*watches), *watches)
	}
	if got := strings.Join((*watches)[0], " "); !strings.HasPrefix(got, "--session s1 --transcript "+tr+" --cwd "+cwd+" --owner ") {
		t.Errorf("watcher argv = %q", got)
	}
	if _, err := os.Stat(filepath.Join(paths.MemoryStateDir(), "watch-s1")); err != nil {
		t.Error("the per-session claim file must exist after the spawn")
	}

	// A failed spawn releases the claim, so the next update dispatch (a re-arm) tries again.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	failed := stubWatcher(t, false)
	run()
	writeStamp(stampPath("s1"), time.Now().Add(-time.Hour), "bg", 6)
	hosttest.WriteEdits(t, tr, 20)
	run()
	if len(*failed) != 2 {
		t.Errorf("a failed watcher spawn must be retried on the next dispatch (got %d)", len(*failed))
	}
	if _, err := os.Stat(filepath.Join(paths.MemoryStateDir(), "watch-s1")); err == nil {
		t.Error("a failed spawn must release its claim file")
	}
}

// The watcher is bound to its session process: once that pid is gone it dispatches the uncovered update and exits.
func TestIdleUpdateWatchExitsWhenOwnerDies(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	spawns := stubSpawn(t, true)
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 6)
	prev := updateWatchPoll
	updateWatchPoll = 5 * time.Millisecond
	t.Cleanup(func() { updateWatchPoll = prev })
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skip("cannot run true:", err)
	}
	done := make(chan int, 1)
	go func() {
		done <- IdleUpdateWatch(WatchOptions{Session: "own", Transcript: tr, CWD: filepath.Dir(tr),
			Idle: UpdateIdleAfter, Owner: cmd.Process.Pid, Stderr: io.Discard})
	}()
	select {
	case rc := <-done:
		if rc != 0 {
			t.Errorf("watch exit = %d, want 0", rc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not exit after its owner died")
	}
	if n := spawns.Update.Load(); n != 1 {
		t.Errorf("final update dispatches after owner death = %d, want 1", n)
	}
}

// A quiet transcript is updated from inside the loop; a vanished transcript ends the watch.
func TestIdleUpdateWatchUpdatesQuietTranscript(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 5)
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(tr, old, old)
	prev := updateWatchPoll
	updateWatchPoll = 5 * time.Millisecond
	t.Cleanup(func() { updateWatchPoll = prev })
	calls := &stubSpawn(t, true).Update
	var note bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- IdleUpdateWatch(WatchOptions{Session: "quiet", Transcript: tr, CWD: filepath.Dir(tr), Idle: time.Second, Stderr: &note})
	}()
	for i := 0; i < 200 && calls.Load() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	_ = os.Remove(tr)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not exit after the transcript vanished")
	}
	if calls.Load() != 1 || !strings.Contains(note.String(), "final update dispatched") {
		t.Errorf("calls=%d note=%q", calls.Load(), note.String())
	}
}

func idleDispatched(tr, session string) bool {
	ok, _ := idleUpdateOnce(tr, filepath.Dir(tr), session, io.Discard)
	return ok
}

func TestIdleUpdateWatchRefusesBadFlags(t *testing.T) {
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	hosttest.WriteEdits(t, tr, 6)
	var errb bytes.Buffer
	if rc := IdleUpdateWatch(WatchOptions{Session: "x", Transcript: tr, CWD: filepath.Join(t.TempDir(), "gone"), Idle: time.Second, Stderr: &errb}); rc != 2 {
		t.Errorf("watch with a missing cwd = %d, want 2", rc)
	}
	if !strings.Contains(errb.String(), "not a directory") {
		t.Errorf("stderr = %q", errb.String())
	}
	if rc := IdleUpdateWatch(WatchOptions{Transcript: tr, CWD: filepath.Dir(tr), Idle: time.Second, Stderr: io.Discard}); rc != 2 {
		t.Errorf("watch without --session = %d, want 2", rc)
	}
}
