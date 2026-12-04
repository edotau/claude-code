package lane

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Route names for the direct-or-lane time rows (owner, 2026-12-03).
const (
	RouteDirect = "direct"
	RouteLane   = "lane"
)

// routeFallback is the lane overhead measured on 2026-12-03 (create to land, mostly review), used until rows exist.
const routeFallback = 12*time.Minute + 14*time.Second

// routeWindow is the recent rows per route the median reads; routeMinRows replace the fallback.
const (
	routeWindow  = 20
	routeMinRows = 5
)

const routeTimesHeader = `---
title: Direct-or-lane wall times
type: data
tags: [worktree, lane, landing, direct, review, overhead]
summary: One row per finished task (direct or lane) so the direct-or-lane note can estimate lane overhead.
---

| date | route | files | wall | load |
| --- | --- | --- | --- | --- |
`

// RouteTimesFile is the memory file the rows are appended to.
func RouteTimesFile() string {
	return filepath.Join(paths.MemoryStoreDir(), "knowledge", "direct-or-lane-times.md")
}

// AppendRouteTime records one finished task's route, file count, wall time and load per CPU; errors are returned.
func AppendRouteTime(route string, files int, wall time.Duration) error {
	file := RouteTimesFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	row := fmt.Sprintf("| %s | %s | %d | %s | %.2f |\n", time.Now().Format("2006-01-02"), route, files,
		wall.Round(time.Second), LoadFactor(context.Background()))
	if migrated, err := migrateRouteHeader(file, row); migrated || err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		if _, err := f.WriteString(routeTimesHeader); err != nil {
			return err
		}
	}
	_, err = f.WriteString(row)
	return err
}

// oldRouteTableHead is the four-column table head written before the load column existed.
const oldRouteTableHead = "| date | route | files | wall |\n| --- | --- | --- | --- |\n"

// migrateRouteHeader widens a four-column head to five plus row in one atomic replace; reports whether it rewrote.
func migrateRouteHeader(file, row string) (bool, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !strings.Contains(string(raw), oldRouteTableHead) {
		return false, nil
	}
	newHead := "| date | route | files | wall | load |\n| --- | --- | --- | --- | --- |\n"
	body := strings.Replace(string(raw), oldRouteTableHead, newHead, 1)
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return true, paths.AtomicWrite(file, []byte(body+row), 0o600)
}

// LoadFactor is one-minute load per CPU, at least 1 (an idle machine does not shorten an estimate); 1 when unknown.
func LoadFactor(ctx context.Context) float64 {
	_, load, err := proc.QuietMachine(ctx, 0)
	if err != nil {
		return 1
	}
	return max(1, load/float64(runtime.NumCPU()))
}

type routeRow struct {
	wall time.Duration
	load float64
}

// RouteEstimate is route's median load-normalized wall times the heavier of current and upper-quartile load (owner).
func RouteEstimate(route string, current float64) (est time.Duration, rows int, measured bool) {
	recent := routeRows(route)
	heavy := max(1, current)
	if len(recent) > 0 {
		loads := make([]float64, len(recent))
		for i, r := range recent {
			loads[i] = r.load
		}
		slices.Sort(loads)
		heavy = max(heavy, loads[len(loads)*3/4])
	}
	if len(recent) < routeMinRows {
		if route == RouteLane {
			return scaleDuration(routeFallback, heavy), len(recent), false
		}
		return 0, len(recent), false
	}
	norm := make([]time.Duration, len(recent))
	for i, r := range recent {
		norm[i] = time.Duration(float64(r.wall) / r.load)
	}
	slices.Sort(norm)
	return scaleDuration(norm[len(norm)/2], heavy), len(recent), true
}

// scaleDuration is d times f rounded to a second, capped at the largest Duration so a huge factor cannot wrap negative.
func scaleDuration(d time.Duration, f float64) time.Duration {
	v := float64(d) * f
	if v >= math.MaxInt64 || math.IsNaN(v) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(v).Round(time.Second)
}

// routeRows is route's last routeWindow rows; a row without a load column counts as load 1.
func routeRows(route string) []routeRow {
	raw, _ := os.ReadFile(RouteTimesFile())
	var out []routeRow
	for line := range strings.Lines(string(raw)) {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) < 4 || strings.TrimSpace(cells[1]) != route {
			continue
		}
		d, err := time.ParseDuration(strings.TrimSpace(cells[3]))
		if err != nil {
			continue
		}
		load := 1.0
		if len(cells) > 4 {
			if l, err := strconv.ParseFloat(strings.TrimSpace(cells[4]), 64); err == nil && l >= 1 && !math.IsInf(l, 0) {
				load = l
			}
		}
		out = append(out, routeRow{wall: d, load: load})
	}
	return out[max(0, len(out)-routeWindow):]
}
