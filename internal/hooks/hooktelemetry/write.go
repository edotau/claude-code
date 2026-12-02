package hooktelemetry

import (
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// telemetryEnv set to "off" stops Record; read only from the hook process's own environment.
const telemetryEnv = "HARNESS_HOOK_TELEMETRY"

// Outcomes a Row reports; Ask counts as deny because Claude renders it as one.
const (
	OutcomeOK      = "ok"
	OutcomeDeny    = "deny"
	OutcomeBlock   = "block"
	OutcomeOverrun = "overrun"
	OutcomePanic   = "panic"
	// OutcomeDropped marks the point a full day file stopped recording; later rows that day are missing.
	OutcomeDropped = "dropped"
)

// Row is one module run; Rule and Verdict are set only when a decision fired, never call text.
type Row struct {
	Event, Module, Outcome string
	Dur                    time.Duration
	Sid, Tool              string
	Rule, Verdict          string
	Legs                   map[string]time.Duration // per-step times under code-constant names
}

type telemetryLine struct {
	T       string             `json:"t"`
	Event   string             `json:"event"`
	Module  string             `json:"module"`
	Ms      float64            `json:"ms"`
	Outcome string             `json:"outcome"`
	Sid     string             `json:"sid,omitempty"`
	Tool    string             `json:"tool,omitempty"`
	Rule    string             `json:"rule,omitempty"`
	Verdict string             `json:"verdict,omitempty"`
	N       int                `json:"n,omitempty"`     // set on a folded counter row: passes in the minute, Ms is their max
	Cache   string             `json:"cache,omitempty"` // paths.CacheSummary at record time
	Legs    map[string]float64 `json:"legs,omitempty"`  // Row.Legs in ms
	Build   string             `json:"build,omitempty"` // Build() of the writing binary; absent on older rows
	Hist    []int              `json:"hist,omitempty"`  // folded rows: calls per foldHistEdges bucket
}

// Build is the id `make install` stamps into the binary; "dev" for an unstamped build.
func Build() string { return cmp.Or(paths.BuildStamp, "dev") }

const legResolution = 100 * time.Microsecond

// legsMs is legs in milliseconds at legResolution; nil when there are none.
func legsMs(legs map[string]time.Duration) map[string]float64 {
	if len(legs) == 0 {
		return nil
	}
	out := make(map[string]float64, len(legs))
	for k, d := range legs {
		out[k] = float64(d.Round(legResolution)) / float64(time.Millisecond)
	}
	return out
}

const telemetrySidLen = 8

// telemetryDir is state/harness/hooks; a test binary writes nothing unless DirForTest names a directory.
var telemetryDir = func() string {
	if testing.Testing() {
		return ""
	}
	return filepath.Join(paths.StateDir(), "hooks")
}

// DirForTest redirects the telemetry directory until the returned restore runs.
func DirForTest(dir string) (restore func()) {
	inflight.Wait() // a writer an earlier test stalled still holds telemetryBusy and would drop this test's rows
	prev, prevWait := telemetryDir, telemetryWait
	telemetryDir, telemetryWait = func() string { return dir }, time.Minute // tests count rows: Record waits for the write
	return func() { telemetryDir, telemetryWait = prev, prevWait }
}

// WaitForTest sets the hook's telemetry wait, for tests that stall the writer on purpose.
func WaitForTest(d time.Duration) (restore func()) {
	prev := telemetryWait
	telemetryWait = d
	return func() { telemetryWait = prev }
}

// A heavy day wrote 4 MiB by 10:08 (~138 B/row), so 16 MiB spans one; the total cap bounds all retained days.
const telemetryDailyBytes = 16 << 20
const telemetryTotalBytes = 128 << 20
const telemetryMarkerReserve = 1 << 10
const telemetryDateLayout = "20060102"
const telemetryRetentionDays = 14

// telemetryWait bounds the disk write a hook waits for; tests widen it.
var telemetryWait = 50 * time.Millisecond

var telemetryBusy atomic.Bool

// inflight counts writer goroutines, so a test can wait out one that outlived its Record.
var inflight sync.WaitGroup

// Record bounds best-effort disk work; a stalled filesystem never holds up a verdict.
func Record(rows []Row) {
	dir := telemetryDir()
	if len(rows) == 0 || dir == "" || os.Getenv(telemetryEnv) == "off" || !telemetryBusy.CompareAndSwap(false, true) {
		return
	}
	rows = append([]Row(nil), rows...)
	done := make(chan struct{})
	inflight.Add(1)
	deadline := time.Now().Add(telemetryWait)
	go func() {
		defer inflight.Done()
		defer close(done)
		defer telemetryBusy.Store(false)
		recordTelemetry(dir, rows, time.Now(), deadline)
	}()
	select {
	case <-done:
	case <-time.After(telemetryWait):
	}
}

func recordTelemetry(dir string, rows []Row, now, deadline time.Time) {
	file := filepath.Join(dir, "telemetry-"+now.Format(telemetryDateLayout)+".jsonl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	// A contended lock waits out the budget instead of dropping the row: the process exits right after.
	_, _ = paths.TryFileLock(file+".lock", time.Until(deadline), func() error {
		appendRows(dir, file, rows, now, deadline)
		return nil
	})
}

func appendRows(dir, file string, rows []Row, now, deadline time.Time) {
	day, err := openTelemetry(file)
	if err != nil {
		return
	}
	defer func() { _ = day.f.Close() }()
	var fold *foldState
	cache := paths.CacheSummary()
	for _, r := range rows {
		if time.Now().After(deadline) {
			break
		}
		if foldable(r) {
			if fold == nil {
				fold = new(rollFold(day, file, now))
			}
			fold.add(r)
			continue
		}
		line, err := json.Marshal(telemetryLine{now.Format(time.RFC3339), r.Event, r.Module, float64(r.Dur) / float64(time.Millisecond), r.Outcome,
			r.Sid[:min(len(r.Sid), telemetrySidLen)], r.Tool, r.Rule, r.Verdict, 0, cache, legsMs(r.Legs), Build(), nil})
		if err != nil {
			return
		}
		if err := appendTelemetry(day, append(line, '\n')); err != nil {
			break
		}
	}
	if fold != nil {
		saveFold(file, fold.addCache(paths.CacheStats()))
	}
	pruneTelemetry(dir, now)
}

// pruneTelemetry uses a daily marker shared by hook processes; only dated telemetry files expire.
func pruneTelemetry(dir string, now time.Time) {
	marker := filepath.Join(dir, "telemetry-"+now.Format(telemetryDateLayout)+".pruned")
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil || f.Close() != nil {
		return
	}
	entries, err := filepath.Glob(filepath.Join(dir, "telemetry-*"))
	if err != nil {
		return
	}
	cutoff := now.AddDate(0, 0, -telemetryRetentionDays).Format(telemetryDateLayout)
	for _, e := range entries {
		name := filepath.Base(e)
		if len(name) < len("telemetry-"+telemetryDateLayout) {
			continue
		}
		date, err := time.Parse(telemetryDateLayout, name[10:18])
		if err != nil || date.Format(telemetryDateLayout) >= cutoff {
			continue
		}
		switch name[18:] {
		case ".jsonl", ".jsonl.lock", ".pruned", ".dropped", ".fold", ".fold.tmp":
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	trimTelemetryBytes(dir, now)
}

// trimTelemetryBytes removes the oldest day files until the rest fit telemetryTotalBytes; today's stays.
func trimTelemetryBytes(dir string, now time.Time) {
	files, err := filepath.Glob(filepath.Join(dir, "telemetry-????????.jsonl"))
	if err != nil {
		return
	}
	var total int64
	sizes := make([]int64, len(files))
	for i, f := range files {
		if st, err := os.Stat(f); err == nil {
			sizes[i] = st.Size()
			total += sizes[i]
		}
	}
	today := "telemetry-" + now.Format(telemetryDateLayout) + ".jsonl"
	for i, f := range files {
		if total <= telemetryTotalBytes || filepath.Base(f) >= today {
			return
		}
		if os.Remove(f) == nil {
			total -= sizes[i]
		}
	}
}

// telemetryDropMarker is the one row a full day file gets, once (an O_EXCL .dropped file); nil when already marked.
func telemetryDropMarker(file string) []byte {
	mk, err := os.OpenFile(strings.TrimSuffix(file, ".jsonl")+".dropped", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil
	}
	_ = mk.Close()
	line, err := json.Marshal(telemetryLine{T: time.Now().Format(time.RFC3339), Event: "telemetry", Module: "telemetry", Outcome: OutcomeDropped, Build: Build()})
	if err != nil {
		return nil
	}
	return append(line, '\n')
}

// telemetryFile is one day file held open for a process's rows, with its tracked size.
type telemetryFile struct {
	f    *os.File
	name string
	size int64
	skip bool // not a regular file, or full: later rows are dropped silently
}

func openTelemetry(file string) (*telemetryFile, error) {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(filepath.Dir(file), 0o700); err == nil {
			f, err = os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		}
	}
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return &telemetryFile{f: f, name: file, size: st.Size(), skip: !st.Mode().IsRegular()}, nil
}

// appendTelemetry holds the daily lock across its size check, write and short-write rollback.
func appendTelemetry(t *telemetryFile, buf []byte) error {
	if t.skip {
		return nil
	}
	if t.size+int64(len(buf)) > telemetryDailyBytes-telemetryMarkerReserve {
		if buf = telemetryDropMarker(t.name); buf == nil || t.size+int64(len(buf)) > telemetryDailyBytes {
			t.skip = true
			return nil
		}
	}
	n, err := t.f.Write(buf)
	if n != len(buf) {
		return errors.Join(err, io.ErrShortWrite, t.f.Truncate(t.size))
	}
	t.size += int64(n)
	return err
}
