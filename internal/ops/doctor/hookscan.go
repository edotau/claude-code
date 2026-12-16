package doctor

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/observe/telemetry"
)

// HookTelemetry reads each telemetry file once, on first use, for both the hook-errors check and the timing table.
type HookTelemetry struct {
	files []string
	hookd string
	once  sync.Once
	scans []telemetry.Scan
	errs  []error
	built time.Time
	stat  error
	agg   hookAgg
}

// NewHookTelemetry covers files; hookd is the installed hook binary whose build time starts the error window.
func NewHookTelemetry(files []string, hookd string) *HookTelemetry {
	return &HookTelemetry{files: files, hookd: hookd}
}

type hookAgg struct {
	groups   map[[2]string]*HookStat
	sessions map[string]*SessionStat
	recent   map[[2]string][]float64
}

func (h *HookTelemetry) load() {
	h.once.Do(func() {
		info, err := os.Stat(h.hookd)
		h.stat = err
		if err == nil {
			h.built = info.ModTime()
		}
		agg := hookAgg{groups: map[[2]string]*HookStat{}, sessions: map[string]*SessionStat{}, recent: map[[2]string][]float64{}}
		for _, events := range h.scanFiles() {
			for _, e := range events {
				agg.add(e, h.built)
			}
		}
		h.agg = agg
	})
}

// hookScanWorkers bounds the day files decoded at once; decoding is the cost and four workers take most of the gain.
const hookScanWorkers = 4

// scanFiles decodes the files concurrently and returns each file's hook events in file order, so sums fold as before.
func (h *HookTelemetry) scanFiles() [][]telemetry.Event {
	events := make([][]telemetry.Event, len(h.files))
	h.scans, h.errs = make([]telemetry.Scan, len(h.files)), make([]error, len(h.files))
	var wg sync.WaitGroup
	slots := make(chan struct{}, hookScanWorkers)
	for i, file := range h.files {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			h.scans[i], h.errs[i] = telemetry.NewRecorder(file).Scan(h.built, func(e telemetry.Event) {
				if e.Kind == "hook" {
					events[i] = append(events[i], e)
				}
			})
		})
	}
	wg.Wait()
	return events
}

func (a hookAgg) add(e telemetry.Event, built time.Time) {
	if e.Kind != "hook" {
		return
	}
	AddHookSample(a.groups, e)
	AddSessionSample(a.sessions, e, e.Items)
	if !e.Timestamp.Before(built) {
		key := [2]string{e.SubKind, e.Name}
		a.recent[key] = append(a.recent[key], e.ElapsedMS)
	}
}

// hookP95BudgetMS is the p95 one module may take on one event before hook-latency names it: hooks run in the turn.
const hookP95BudgetMS = 50

// hookBudgetMinRuns keeps a module with fewer runs since the build out of hook-latency: its p95 is one sample.
const hookBudgetMinRuns = 20

// Latency names each module whose p95 since the installed hook binary was built is over hookP95BudgetMS; report-only.
func (h *HookTelemetry) Latency(context.Context) []Finding {
	h.load()
	if h.stat != nil {
		return []Finding{{Status: StatusSkip, Summary: "hook binary not installed", Detail: h.hookd}}
	}
	var out []Finding
	checked := 0
	for key, ms := range h.agg.recent {
		if len(ms) < hookBudgetMinRuns {
			continue
		}
		checked++
		sorted := slices.Sorted(slices.Values(ms))
		if p95 := NearestRank(sorted, 95); p95 > hookP95BudgetMS {
			out = append(out, Finding{Status: StatusWarn, Summary: fmt.Sprintf(
				"%s %s p95 %.1f ms over the %d ms budget (p50 %.1f ms, max %.1f ms, %d runs)",
				key[0], key[1], p95, hookP95BudgetMS, NearestRank(sorted, 50), sorted[len(sorted)-1], len(ms))})
		}
	}
	slices.SortFunc(out, func(a, b Finding) int { return strings.Compare(a.Summary, b.Summary) })
	if len(out) == 0 {
		return []Finding{{Status: StatusOK, Summary: fmt.Sprintf("%d module-event pairs within the %d ms p95 budget since %s",
			checked, hookP95BudgetMS, h.built.Local().Format("01-02 15:04"))}}
	}
	return out
}

// Errors counts module errors recorded since the installed hook binary was built; older rows are history.
func (h *HookTelemetry) Errors(context.Context) []Finding {
	h.load()
	if h.stat != nil {
		return []Finding{{Status: StatusSkip, Summary: "hook binary not installed", Detail: h.hookd}}
	}
	var out []Finding
	for i, file := range h.files {
		if err := cmpErr(h.errs[i], h.scans[i].FaultErr); err != nil {
			out = append(out, Finding{Status: StatusWarn, Summary: "telemetry unreadable: " + file, Detail: err.Error()})
		}
		for _, f := range h.scans[i].Faults {
			out = append(out, Finding{
				Status:  StatusWarn,
				Summary: fmt.Sprintf("%s %s: %s at %s", f.SubKind, f.Name, f.Error, f.Timestamp.Local().Format("01-02 15:04:05")),
				Detail:  f.Detail,
			})
		}
	}
	if len(out) == 0 {
		summary := "no module errors since the hook binary was built, " + h.built.Local().Format("01-02 15:04")
		return []Finding{{Status: StatusOK, Summary: summary}}
	}
	return out
}

// cmpErr is the error a file's check reports: the read failure, else the first line the strict reader rejects.
func cmpErr(read, strict error) error {
	if read != nil {
		return read
	}
	return strict
}

// Report keeps raw samples across day files so percentiles are exact, not merged per-file estimates.
func (h *HookTelemetry) Report() (HooksReport, error) {
	h.load()
	rep := HooksReport{Files: h.files, Hooks: []*HookStat{}}
	if rep.Files == nil {
		rep.Files = []string{}
	}
	for i := range h.files {
		if h.errs[i] != nil {
			return rep, h.errs[i]
		}
		rep.Malformed += h.scans[i].Malformed
	}
	for _, st := range h.agg.groups {
		slices.Sort(st.Ms)
		st.Count, st.P50MS, st.P95MS = len(st.Ms), NearestRank(st.Ms, 50), NearestRank(st.Ms, 95)
		rep.Hooks = append(rep.Hooks, st)
	}
	slices.SortFunc(rep.Hooks, func(a, b *HookStat) int {
		if a.Event != b.Event {
			return strings.Compare(a.Event, b.Event)
		}
		return strings.Compare(a.Module, b.Module)
	})
	return SummarizeSessions(rep, h.agg.sessions), nil
}
