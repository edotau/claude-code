package agent

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/inflight"
	"github.com/edotau/claude-code/internal/routing/route"
)

// RecordsSince drops only files last written before since and keeps the rest newest first.
func TestRecordsSince(t *testing.T) {
	setConfigDir(t)
	now := time.Now()
	var ids []string
	for i := range 3 {
		ids = append(ids, fixtureRecord(t, NewRecord("codex", RunOptions{Prompt: "p"}, now.Add(time.Duration(i-3)*time.Hour))).ID)
	}
	old := now.Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(paths.DispatchDir(), ids[0]+".json"), old, old); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range RecordsSince(now.Add(-time.Hour)) {
		got = append(got, r.ID)
	}
	if want := []string{ids[2], ids[1]}; !slices.Equal(got, want) {
		t.Errorf("RecordsSince = %v, want %v", got, want)
	}
}

// ReadRecentWith selects what a full decode plus the caller's own check selects, decoys and torn files included.
func TestReadRecentWithMatchesFullDecode(t *testing.T) {
	setConfigDir(t)
	base := time.Date(2026, 10, 16, 21, 0, 0, 0, time.UTC)
	parent := "20261016T210000.000-codex"
	save := func(i int, mut func(*Record)) {
		r := NewRecord("codex", RunOptions{Prompt: "p"}, base.Add(time.Duration(i)*time.Minute))
		mut(&r)
		fixtureRecord(t, r)
	}
	done := wire.Result{Model: "m"}
	save(0, func(r *Record) { r.Parent = "" })
	save(1, func(r *Record) { r.Parent = parent })
	save(2, func(r *Record) { r.Parent = parent; r.Finish(done, nil, time.Second) })
	save(3, func(r *Record) { r.Finish(wire.Result{}, errors.New("failed"), time.Second) })
	save(4, func(r *Record) {
		r.Request.Prompt = `say "status": "running" and "` + parent + `"`
		r.Finish(done, nil, time.Second)
	})
	save(5, func(r *Record) { r.Error = "running " + parent; r.Finish(done, nil, time.Second); r.Parent = "other" })
	save(6, func(r *Record) { r.Request.Prompt = "\"running\" " + parent; r.Finish(done, nil, time.Second) })
	writeRawDispatch(t, "20261016T220000.000-torn", `{"schema":1,"status":"running","parent":"`+parent)
	writeRawDispatch(t, "20261016T220001.000-empty", "")
	for name, tc := range map[string]struct {
		needle string
		keep   func(Record) bool
	}{
		"running": {inflight.RunningToken, func(r Record) bool { return r.Status == "running" }},
		"parent":  {jsonToken(parent), func(r Record) bool { return r.Parent == parent }},
		"absent":  {jsonToken("nobody"), func(r Record) bool { return r.Parent == "nobody" }},
	} {
		got, err := ReadRecentWith(AllRecords, tc.needle)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range got {
			if tc.keep(r) {
				ids = append(ids, r.ID)
			}
		}
		if want := prefilterOracle(tc.keep); !slices.Equal(ids, want) || len(want) == 0 && name != "absent" {
			t.Errorf("%s: prefiltered = %v, full decode = %v", name, ids, want)
		}
	}
}

// A FIFO named like a record (newest) is skipped by both read paths instead of blocking them.
func TestReadRecentSkipsFIFO(t *testing.T) {
	mkfifo := "/usr/bin/mkfifo" // TestMain's PATH holds no system tools
	if _, err := os.Stat(mkfifo); err != nil {
		t.Skip("no mkfifo")
	}
	setConfigDir(t)
	want := fixtureRecord(t, NewRecord("codex", RunOptions{Prompt: "p"}, time.Now().Add(-time.Minute))).ID
	if out, err := exec.Command(mkfifo, filepath.Join(paths.DispatchDir(), "99991231T235959.999-hang.json")).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v %s", err, out)
	}
	done := make(chan []Record, 2)
	go func() {
		one, _ := ReadRecent(1)
		all, _ := ReadRecentWith(AllRecords, "")
		done <- one
		done <- all
	}()
	for _, path := range []string{"ReadRecent", "readAllRecent"} {
		select {
		case got := <-done:
			if len(got) != 1 || got[0].ID != want {
				t.Errorf("%s = %v, want only %s", path, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked on the FIFO", path)
		}
	}
}

// BenchmarkRunningRecentAllRecords2000 scans a full dispatch log (the 2000 kept records), 5 of them running.
func BenchmarkRunningRecentAllRecords2000(b *testing.B) {
	setConfigDir(b)
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	running := map[int]bool{10: true, 1000: true, 1500: true, 1990: true, 1999: true}
	for i := range DispatchKeep() {
		rec := benchAskRecord(base.Add(time.Duration(i)*time.Minute), i)
		if !running[i] {
			rec.Status, rec.DurationMs, rec.Usage = "ok", 93_000, &wire.Usage{InputTokens: 41_000, OutputTokens: 2_300}
		}
		body, err := rec.encode()
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rec.ID+".json"), body, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	if got, err := RunningRecent(AllRecords); err != nil || len(got) != len(running) {
		b.Fatalf("RunningRecent = %d records, %v; want %d", len(got), err, len(running))
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = RunningRecent(AllRecords)
	}
}

// A present canonical key beats the older alias; only a Databricks answer has an identity; a bare provider is a profile
func TestRecordAliasesAndIdentityRules(t *testing.T) {
	got, err := decodeRecord([]byte(`{"id":"x","billing_key":"","account":"old","fallback_from":"","fallback":"codex"}`))
	if err != nil || got.Account != "" || got.Fallback != "" {
		t.Errorf("got %+v err=%v, want the present empty canonical keys kept", got, err)
	}
	b, _ := json.Marshal(Record{ID: "x", Provider: "dev", RanIdentity: "sp", RanRoute: route.Route{Provider: "openai", Profile: "p"}})
	if s := string(b); strings.Contains(s, `"identity"`) {
		t.Errorf("encoded = %s, want no identity on an openai row", s)
	}
	b, _ = json.Marshal(Record{ID: "x", Provider: "dev"})
	if s := string(b); !strings.Contains(s, `"ran_route":{"profile":"dev"}`) {
		t.Errorf("encoded = %s, want ran_route holding the profile only", s)
	}
}

// Records already on disk keep their old provider, ran_identity, fallback and colon-form request keys readable.
func TestDecodeOldRecordShapes(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		check    func(Record) bool
	}{
		{"provider and identity", `{"id":"x","provider":"dev","ran_identity":"sp","account":"acct","fallback":"claude","fallback_policy":"all","ran_route":"databricks:dev"}`,
			func(r Record) bool {
				return r.Provider == "dev" && r.RanIdentity == "sp" && r.Fallback == "claude" && r.Account == "acct" && r.FallbackPolicy == "all"
			}},
		{"route profile beats provider", `{"id":"x","provider":"qa","ran_route":{"provider":"databricks","profile":"dev"}}`,
			func(r Record) bool { return r.Provider == "dev" }},
		{"legacy provider fills empty profile", `{"id":"x","provider":"qa","ran_route":{"provider":"databricks"}}`,
			func(r Record) bool { return r.Provider == "qa" }},
		{"fallback names", `{"fallback_from":"codex","fallback_mode":"none"}`,
			func(r Record) bool { return r.Fallback == "codex" && r.FallbackPolicy == "none" }},
		{"colon request provider", `{"request":{"Provider":"databricks:qa"}}`,
			func(r Record) bool {
				return r.Request.EffectiveRoute() == (route.Route{Provider: "databricks", Profile: "qa"}) && r.Request.Provider == "qa"
			}},
	} {
		got, err := decodeRecord([]byte(tc.in))
		if err != nil || !tc.check(got) {
			t.Errorf("%s: got %+v err=%v", tc.name, got, err)
		}
	}
}

// Old keys re-encode to the canonical ones and decode back to the same identity.
func TestDecodeOldRecordKeysRoundTrip(t *testing.T) {
	rec, err := decodeRecord([]byte(`{"id":"x","agent":"codex","provider":"dev","ran_identity":"sp","account":"acct","ran_route":"databricks:dev"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for key, present := range map[string]bool{`"provider":"dev"`: false, "ran_identity": false, `"billing_key":"acct"`: true, `"identity":"sp"`: true} {
		if strings.Contains(s, key) != present {
			t.Errorf("encoded = %s, want %s present = %v", s, key, present)
		}
	}
	again, err := decodeRecord(b)
	if err != nil {
		t.Fatal(err)
	}
	if again.RanRoute != (route.Route{Provider: "databricks", Profile: "dev", Identity: "sp"}) {
		t.Errorf("round trip route = %+v", again.RanRoute)
	}
	if again.Provider != "dev" || again.RanIdentity != "sp" {
		t.Errorf("round trip = %+v", again)
	}
}

func TestRunningRecentActiveIndexLifecycleAndFallback(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	r1 := saveRunning(t, "codex", "one", base)
	settleCoarseDir(t, dir)
	if !indexedExists(dir) {
		ReconcileActive(dir)
	}
	r2 := saveRunning(t, "claude", "two", base.Add(time.Minute))
	if !indexedExists(dir) {
		t.Fatal("Save of second record dropped active/.indexed watermark")
	}
	r3 := ClaimRecord("gemini", RunOptions{Prompt: "three"}, base.Add(2*time.Minute))
	settleCoarseDir(t, dir)
	wantRunning(t, []string{r3.ID, r2.ID, r1.ID})
	if !indexSynced(dir) {
		t.Fatal("RunningRecent did not advance active/.indexed after delta scan")
	}
	r1.Status = wire.StatusOK
	fixtureRecord(t, r1)
	wantNoMarker(t, dir, r1.ID)
	// Stale marker (record finished on disk without Save) is lazily unlinked by RunningRecent.
	if err := os.WriteFile(markerPath(dir, r1.ID), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wantRunning(t, []string{r3.ID, r2.ID})
	wantNoMarker(t, dir, r1.ID)
}

func TestRunningRecentDeltaCatchesBackdatedAndConcurrentRawWrites(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	base := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	r1 := saveRunning(t, "codex", "one", base)
	ReconcileActive(dir)
	// Backdated unlocked raw write + non-record churn: ctime delta still discovers it without a full scan.
	raw := NewRecord("claude", RunOptions{Prompt: "backdated"}, base.Add(time.Minute))
	writeEncodedRaw(t, raw, "running")
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, raw.ID+".json"), old, old); err != nil {
		t.Fatal(err)
	}
	settleCoarseDir(t, dir)
	wantRunning(t, []string{raw.ID, r1.ID})
	if !indexSynced(dir) {
		t.Fatal("delta scan did not advance active/.indexed after quiet catchup")
	}
	// Concurrent raw write during delta scan must prevent advancing .indexed past the unseen write.
	r2 := saveRunning(t, "gemini", "two", base.Add(2*time.Minute))
	mid := NewRecord("claude", RunOptions{Prompt: "mid-delta"}, base.Add(3*time.Minute))
	t.Cleanup(func() { activeRebuildHook = nil })
	activeRebuildHook = func(d string) {
		activeRebuildHook = nil
		writeEncodedRaw(t, mid, "running")
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(d, future, future)
	}
	_, err := RunningRecent(AllRecords)
	if err != nil {
		t.Fatal(err)
	}
	if activeIndexValid(dir) {
		t.Fatal("delta scan certified .indexed over a concurrent raw write")
	}
	wantRunning(t, []string{mid.ID, r2.ID, raw.ID, r1.ID})
}

func TestRunningRecentUnreadableRecordBlocksCertification(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 000")
	}
	setConfigDir(t)
	dir := paths.DispatchDir()
	base := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	r1 := saveRunning(t, "codex", "one", base)
	ReconcileActive(dir)
	raw := NewRecord("claude", RunOptions{Prompt: "unreadable"}, base.Add(time.Minute))
	writeEncodedRaw(t, raw, "running")
	rawPath := filepath.Join(dir, raw.ID+".json")
	if err := os.Chmod(rawPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rawPath, 0o600) })
	if _, err := RunningRecent(AllRecords); err != nil {
		t.Fatal(err)
	}
	if activeIndexValid(dir) {
		t.Fatal("RunningRecent certified .indexed over an unreadable running record")
	}
	ReconcileActive(dir)
	if activeIndexValid(dir) {
		t.Fatal("ReconcileActive certified .indexed over an unreadable running record")
	}
	if err := os.Chmod(rawPath, 0o600); err != nil {
		t.Fatal(err)
	}
	settleCoarseDir(t, dir)
	wantRunning(t, []string{raw.ID, r1.ID})
	if !indexSynced(dir) {
		t.Fatal("RunningRecent did not certify .indexed after record became readable")
	}
	checkWholeSecondMtimeRacyWindow(t, dir)
}

func checkWholeSecondMtimeRacyWindow(t *testing.T, dir string) {
	t.Helper()
	// Whole-second coarse mtimes must settle past RacyWindow before certification or fast-path eligibility.
	recent := time.Now().Truncate(time.Second)
	if err := os.Chtimes(dir, recent, recent); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(indexedPath(dir))
	certifyAt(dir, recent)
	if indexedExists(dir) {
		t.Fatal("certifyAt certified an unsettled whole-second mtime inside RacyWindow")
	}
	if err := os.WriteFile(indexedPath(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(indexedPath(dir), recent, recent); err != nil {
		t.Fatal(err)
	}
	if activeIndexValid(dir) {
		t.Fatal("activeIndexValid accepted a fresh whole-second mtime inside RacyWindow")
	}
	settled := recent.Add(-paths.RacyWindow - time.Second)
	if err := os.Chtimes(dir, settled, settled); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(indexedPath(dir))
	certifyAt(dir, settled)
	if !activeIndexValid(dir) {
		t.Fatal("activeIndexValid rejected a settled whole-second mtime past RacyWindow")
	}
}

func settleCoarseDir(t *testing.T, dir string) {
	t.Helper()
	dfi, err := os.Stat(dir)
	if err != nil || dfi.ModTime().Nanosecond() != 0 {
		return
	}
	past := time.Now().Add(-paths.RacyWindow - time.Second).Truncate(time.Second)
	if err := os.Chtimes(dir, past, past); err != nil {
		t.Fatal(err)
	}
}

func indexSynced(dir string) bool {
	sfi, err := os.Stat(indexedPath(dir))
	if err != nil {
		return false
	}
	dfi, err := os.Stat(dir)
	return err == nil && !dfi.ModTime().After(sfi.ModTime())
}

func TestReconcileActiveRepairsDrift(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	live := saveRunning(t, "codex", "live", time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC))
	_ = os.Remove(markerPath(dir, live.ID))
	ghost := markerPath(dir, "20261127T090000.000-ghost")
	if err := os.WriteFile(ghost, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ReconcileActive(dir)
	if _, err := os.Stat(markerPath(dir, live.ID)); err != nil {
		t.Fatalf("ReconcileActive did not restore missing marker: %v", err)
	}
	wantNoMarker(t, dir, "20261127T090000.000-ghost")
}

// TestReconcileActiveKeepsLiveClaimedDuringRebuild keeps a marker claimed between snapshot and delete.
func TestReconcileActiveKeepsLiveClaimedDuringRebuild(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	_ = saveRunning(t, "codex", "old", time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	id := recordID(time.Date(2026, 11, 27, 12, 1, 0, 0, time.UTC), "claude")
	t.Cleanup(func() { activeRebuildHook = nil })
	activeRebuildHook = func(d string) { claimLiveDuringRebuild(t, d, id) }
	seedActiveIndex(dir)
	if _, err := os.Stat(markerPath(dir, id)); err != nil {
		t.Fatalf("rebuild deleted the marker claimed after its snapshot: %v", err)
	}
	if _, err := os.Stat(indexedPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("torn rebuild certified .indexed: %v", err)
	}
}

// TestSaveDoesNotCertifyStaleIndex drops .indexed after a failed marker write and after a raw extra record.
func TestSaveDoesNotCertifyStaleIndex(t *testing.T) {
	setConfigDir(t)
	dir := paths.DispatchDir()
	r := saveRunning(t, "codex", "one", time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC))
	settleCoarseDir(t, dir)
	if !indexedExists(dir) {
		ReconcileActive(dir)
	}
	if _, err := os.Stat(indexedPath(dir)); err != nil {
		t.Fatalf("first Save did not stamp .indexed: %v", err)
	}
	blockMarker(t, dir, r.ID)
	r.Request.Prompt = "changed"
	fixtureRecord(t, r)
	if _, err := os.Stat(indexedPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("failed marker write left .indexed: %v", err)
	}
	if err := os.Remove(markerPath(dir, r.ID)); err != nil {
		t.Fatal(err)
	}
	wantRawSaveLeavesIndexStale(t, dir, r)
}

func BenchmarkRunningRecentActiveIndex(b *testing.B) {
	setConfigDir(b)
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	running := map[int]bool{10: true, 1000: true, 1500: true, 1990: true, 1999: true}
	for i := range DispatchKeep() {
		rec := benchAskRecord(base.Add(time.Duration(i)*time.Minute), i)
		if !running[i] {
			rec.Status, rec.DurationMs, rec.Usage = "ok", 93_000, &wire.Usage{InputTokens: 41_000, OutputTokens: 2_300}
		}
		body, err := rec.encode()
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rec.ID+".json"), body, 0o600); err != nil {
			b.Fatal(err)
		}
		syncActiveMarker(dir, rec.ID, running[i])
	}
	if got, err := RunningRecent(AllRecords); err != nil || len(got) != len(running) {
		b.Fatalf("RunningRecent = %d records, %v; want %d", len(got), err, len(running))
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _ = RunningRecent(AllRecords)
	}
}

func benchActiveDir(b *testing.B, count int) (string, Record) {
	b.Helper()
	setConfigDir(b)
	dir := paths.DispatchDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		b.Fatal(err)
	}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var live Record
	for i := range count {
		rec := benchAskRecord(base.Add(time.Duration(i)*time.Minute), i)
		if i != count-1 {
			rec.Status, rec.DurationMs, rec.Usage = "ok", 93_000, &wire.Usage{InputTokens: 41_000, OutputTokens: 2_300}
		} else {
			live = rec
		}
		body, err := rec.encode()
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rec.ID+".json"), body, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ReconcileActive(dir)
	return dir, live
}

func BenchmarkRunningRecentAfterSave(b *testing.B) {
	_, live := benchActiveDir(b, 500)
	prompts := [2]string{"update-a", "update-b"}
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		live.Request.Prompt = prompts[i&1]
		i++
		if err := live.Save(); err != nil {
			b.Fatal(err)
		}
		if got, err := RunningRecent(AllRecords); err != nil || len(got) != 1 {
			b.Fatalf("RunningRecent = %d, %v; want 1", len(got), err)
		}
	}
}

func BenchmarkRunningRecentMiss(b *testing.B) {
	dir, _ := benchActiveDir(b, 500)
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		dropActiveIndexed(dir)
		b.StartTimer()
		if got, err := RunningRecent(AllRecords); err != nil || len(got) != 1 {
			b.Fatalf("RunningRecent = %d, %v; want 1", len(got), err)
		}
	}
}

// writeEncodedRaw writes a record the way Save does, without touching the active index.
func writeEncodedRaw(t *testing.T, r Record, status string) {
	t.Helper()
	r.Status = status
	body, err := r.encode()
	if err != nil {
		t.Fatal(err)
	}
	writeRawDispatch(t, r.ID, string(body))
}

func saveRunning(t *testing.T, agentName, prompt string, at time.Time) Record {
	t.Helper()
	r := NewRecord(agentName, RunOptions{Prompt: prompt}, at)
	fixtureRecord(t, r)
	return r
}

func wantRunning(t *testing.T, ids []string) {
	t.Helper()
	got, err := RunningRecent(AllRecords)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("RunningRecent = %+v, %v; want %v", got, err, ids)
	}
	for i, id := range ids {
		if got[i].ID != id {
			t.Fatalf("RunningRecent[%d] = %s, want %s", i, got[i].ID, id)
		}
	}
}

func markerPath(dir, id string) string { return filepath.Join(activeDir(dir), id+".json") }

// blockMarker replaces id's marker file with a directory so the next WriteFile of it fails.
func blockMarker(t *testing.T, dir, id string) {
	t.Helper()
	path := markerPath(dir, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func wantNoMarker(t *testing.T, dir, id string) {
	t.Helper()
	if _, err := os.Stat(markerPath(dir, id)); !os.IsNotExist(err) {
		t.Fatalf("marker %s still present: %v", id, err)
	}
}

// claimLiveDuringRebuild writes a running record and its marker after the rebuild snapshotted dir, once.
func claimLiveDuringRebuild(t *testing.T, dir, id string) {
	t.Helper()
	activeRebuildHook = nil
	body := []byte(`{"schema":1,"id":"` + id + `","agent":"claude","status":"running"}`)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath(dir, id), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	noteActiveGen() // a real Save/claim bumps the generation the locked snapshot compares
	now := time.Now()
	if err := os.Chtimes(dir, now, now); err != nil {
		t.Fatal(err)
	}
}

// wantRawSaveLeavesIndexStale adds an unindexed running record, Saves another, and requires .indexed to stay uncertified.
func wantRawSaveLeavesIndexStale(t *testing.T, dir string, r Record) {
	t.Helper()
	settleCoarseDir(t, dir)
	ReconcileActive(dir)
	if _, err := os.Stat(indexedPath(dir)); err != nil {
		t.Fatalf("reconcile did not stamp .indexed: %v", err)
	}
	rawAt := time.Date(2026, 11, 27, 13, 1, 0, 0, time.UTC)
	raw := NewRecord("claude", RunOptions{Prompt: "raw"}, rawAt)
	writeEncodedRaw(t, raw, "running")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(dir, future, future); err != nil {
		t.Fatal(err)
	}
	r.Request.Prompt = "again"
	fixtureRecord(t, r)
	if activeIndexValid(dir) {
		t.Fatal("Save certified a stale index over raw fixture")
	}
	got, err := RunningRecent(AllRecords)
	if err != nil || len(got) != 2 {
		t.Fatalf("RunningRecent after raw fixture = %+v, %v; want both running records", got, err)
	}
}
