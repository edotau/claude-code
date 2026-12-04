package lane

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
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

| date | route | files | wall |
| --- | --- | --- | --- |
`

// RouteTimesFile is the memory file the rows are appended to.
func RouteTimesFile() string {
	return filepath.Join(paths.MemoryStoreDir(), "knowledge", "direct-or-lane-times.md")
}

// AppendRouteTime records one finished task's route, file count and wall time; errors are returned, never fatal.
func AppendRouteTime(route string, files int, wall time.Duration) error {
	file := RouteTimesFile()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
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
	_, err = fmt.Fprintf(f, "| %s | %s | %d | %s |\n", time.Now().Format("2006-01-02"), route, files, wall.Round(time.Second))
	return err
}

// RouteEstimate is the median wall of route's recent rows; measured is false on the 2026-12-03 fallback.
func RouteEstimate(route string) (est time.Duration, rows int, measured bool) {
	raw, _ := os.ReadFile(RouteTimesFile())
	var walls []time.Duration
	for line := range strings.Lines(string(raw)) {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) != 4 || strings.TrimSpace(cells[1]) != route {
			continue
		}
		if d, err := time.ParseDuration(strings.TrimSpace(cells[3])); err == nil {
			walls = append(walls, d)
		}
	}
	walls = walls[max(0, len(walls)-routeWindow):]
	if len(walls) < routeMinRows {
		if route == RouteLane {
			return routeFallback, len(walls), false
		}
		return 0, len(walls), false
	}
	slices.Sort(walls)
	return walls[len(walls)/2], len(walls), true
}
