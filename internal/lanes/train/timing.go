package train

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// Timing is one train pass's wall time per land phase; Other is the remainder (queue snapshot, pool, bookkeeping).
type Timing struct {
	Rebase, Ledger, BuildVet, Test, FastForward, Clean, Other, Total time.Duration
	Load                                                             float64
}

// String is the one-line summary printed after the landed lines.
func (tm Timing) String() string {
	r := func(d time.Duration) string { return d.Round(10 * time.Millisecond).String() }
	return "land timing: rebase " + r(tm.Rebase) + ", ledger " + r(tm.Ledger) + ", build+vet " + r(tm.BuildVet) +
		", test " + r(tm.Test) + ", fast-forward " + r(tm.FastForward) + ", clean " + r(tm.Clean) +
		", other " + r(tm.Other) + ", total " + r(tm.Total) + ", load " + loadString(tm.Load)
}

// loadScale rounds load to two decimal places.
const loadScale = 100

func loadString(f float64) string {
	b, _ := json.Marshal(float64(int(f*loadScale+0.5)) / loadScale)
	return string(b)
}

// phaseClock sums phase durations across the goroutines of one pass; every method is a no-op on nil.
type phaseClock struct {
	mu                                     sync.Mutex
	rebase, ledger, gate, buildVet, ff, cl time.Duration
	waveBuildVet                           time.Duration
}

type phase int

const (
	phaseRebase phase = iota
	phaseLedger
	phaseFF
	phaseClean
)

func (c *phaseClock) add(p phase, d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch p {
	case phaseRebase:
		c.rebase += d
	case phaseLedger:
		c.ledger += d
	case phaseFF:
		c.ff += d
	case phaseClean:
		c.cl += d
	}
}

// addGate ends one verification wave: its wall time joins gate and its longest build+vet joins buildVet.
func (c *phaseClock) addGate(d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gate += d
	c.buildVet += c.waveBuildVet
	c.waveBuildVet = 0
	c.mu.Unlock()
}

// noteBuildVet keeps the longest build+vet in the current wave: rungs run concurrently, so it is the critical path.
func (c *phaseClock) noteBuildVet(d time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.waveBuildVet = max(c.waveBuildVet, d)
	c.mu.Unlock()
}

// timing folds the sums into a Timing; test is gate wall minus build+vet, rebase excludes the ledger check.
func (c *phaseClock) timing(total time.Duration, load float64) Timing {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := Timing{
		Rebase: max(0, c.rebase-c.ledger), Ledger: c.ledger, BuildVet: min(c.buildVet, c.gate),
		FastForward: c.ff, Clean: c.cl, Total: total, Load: load,
	}
	tm.Test = c.gate - tm.BuildVet
	tm.Other = max(0, total-tm.Rebase-tm.Ledger-tm.BuildVet-tm.Test-tm.FastForward-tm.Clean)
	return tm
}

type timingRow struct {
	Time    string  `json:"time"`
	Lane    string  `json:"lane"`
	Files   int     `json:"files"`
	Batch   int     `json:"batch"`
	Phases  phaseMs `json:"ms"`
	TotalMs int64   `json:"total_ms"`
	Load    float64 `json:"load"`
}

type phaseMs struct {
	Rebase      int64 `json:"rebase"`
	Ledger      int64 `json:"ledger"`
	BuildVet    int64 `json:"build_vet"`
	Test        int64 `json:"test"`
	FastForward int64 `json:"fast_forward"`
	Clean       int64 `json:"clean"`
	Other       int64 `json:"other"`
}

// stampTiming attaches tm to every lane this pass landed and appends one JSONL row per lane; write errors are warned.
func (t *Train) stampTiming(ctx context.Context, landed []Outcome, tm Timing) {
	batch := 0
	for _, o := range landed {
		if o.Reason == "landed" {
			batch++
		}
	}
	for i := range landed {
		if landed[i].Reason != "landed" {
			continue
		}
		landed[i].Timing = &tm
		files, _ := t.git.DiffNames(ctx, landed[i].BeforeOID, landed[i].AfterOID)
		row := timingRow{
			Time: time.Now().UTC().Format(time.RFC3339), Lane: landed[i].Lane, Files: len(files), Batch: batch,
			Phases: phaseMs{
				Rebase: tm.Rebase.Milliseconds(), Ledger: tm.Ledger.Milliseconds(), BuildVet: tm.BuildVet.Milliseconds(),
				Test: tm.Test.Milliseconds(), FastForward: tm.FastForward.Milliseconds(), Clean: tm.Clean.Milliseconds(),
				Other: tm.Other.Milliseconds(),
			},
			TotalMs: tm.Total.Milliseconds(), Load: tm.Load,
		}
		if err := appendLandTiming(row); err != nil {
			t.warnf("train: land timing row for %s not written: %v\n", row.Lane, err)
		}
	}
}

func appendLandTiming(row timingRow) error {
	data, err := json.Marshal(row)
	if err != nil {
		return err
	}
	return paths.AppendLine(filepath.Join(paths.StateDir(), "lanes", "land-timing.jsonl"), data)
}
