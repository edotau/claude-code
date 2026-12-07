package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

const (
	// liveTask is a live cell's whole prompt: one word back proves the route end to end.
	liveTask = "Reply with the single word ok."
	// liveWorkers keeps the fan-out under the rate limit a workspace applies to parallel small requests.
	liveWorkers = 3
	// liveTimeout is the per-check limit doctor uses for the live matrix when --timeout is not given.
	liveTimeout = 4 * time.Minute
)

var liveAgents = []route.AgentID{
	route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
}

// liveCell is one pair to prove; runner is empty for the route's own runner, named by own where a default replaces it.
type liveCell struct {
	agent    route.AgentID
	provider route.ProviderID
	runner   route.Runner
	own      route.Runner
}

// ownRunner is the agent's pinned runner where a runner default would replace it; "" leaves the choice to the planner.
func ownRunner(tbl *table.Table, agent route.AgentID, provider route.ProviderID) route.Runner {
	replaced := slices.ContainsFunc(tbl.RunnerDefaults(), func(d table.RunnerDefault) bool {
		return d.Agent == agent && d.Provider == provider
	})
	if !replaced {
		return ""
	}
	shipped, _ := table.LoadJSON(assets.RoutingDefaults()) // a stored pin may name no runner; the shipped pin does
	for _, t := range []*table.Table{tbl, shipped} {
		if pin, ok := t.Pin(agent); ok && pin.Runner != "" {
			return pin.Runner
		}
	}
	return ""
}

// checkLive dispatches one tiny task through every agent and provider pair that resolves to a route.
func checkLive(ctx context.Context) []doctor.Finding {
	self, err := os.Executable()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "own binary path unknown", Detail: err.Error()}}
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "vault unreadable", Detail: err.Error()}}
	}
	reg, err := loadProviderRegistry(store)
	tbl, _ := loadRoutingTable(store) // nil without a table: every cell then keeps the planner's runner
	_ = store.Close()                 // the registry is a copy; a close error cannot change the cells
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "provider registry unreadable", Detail: err.Error()}}
	}
	var cells []liveCell
	for _, agent := range liveAgents {
		for _, provider := range reg.AllProviders() {
			if provider.Disabled {
				continue
			}
			cells = append(cells, liveCell{agent: agent, provider: provider.ID, own: ownRunner(tbl, agent, provider.ID)})
			// The Pi runner is the other way a pooled provider is reached, and it breaks apart from the vendor CLIs.
			if provider.ID == route.ProviderDatabricks {
				cells = append(cells, liveCell{agent: agent, provider: provider.ID, runner: route.RunnerPi})
			}
		}
	}
	out, _ := parallel.Map(ctx, liveWorkers, cells, func(ctx context.Context, c liveCell) (doctor.Finding, error) {
		return liveFinding(ctx, self, c), nil
	})
	return out
}

// liveFinding runs the task on one cell; a pair the planner has no route for is a skip, not a fault.
func liveFinding(ctx context.Context, self string, c liveCell) doctor.Finding {
	label := string(c.agent) + "@" + string(c.provider)
	args := []string{"agents", "dispatch", "--agent", string(c.agent), "--provider", string(c.provider)}
	if c.runner != "" {
		label += "/" + string(c.runner)
	}
	if runner := cmp.Or(c.runner, c.own); runner != "" {
		args = append(args, "--runner", string(runner))
	}
	var res struct {
		Record subagents.Dispatch `json:"record"`
	}
	start := time.Now()
	err := selfJSON(ctx, self, &res, append(args, "--timeout", "90s", "--format", "json", "--", liveTask)...)
	took := time.Since(start).Round(100 * time.Millisecond)
	model := res.Record.Route.DisplayModel()
	switch {
	case err != nil && strings.Contains(err.Error(), "no route"):
		return doctor.Finding{Status: doctor.StatusSkip, Summary: label + ": no route"}
	case err != nil:
		return doctor.Finding{Status: doctor.StatusWarn, Summary: label + ": dispatch gave no record", Detail: err.Error()}
	case res.Record.Status != status.DispatchOK:
		summary := fmt.Sprintf("%s: %s on %s", label, res.Record.Status, model)
		return doctor.Finding{Status: doctor.StatusWarn, Summary: summary, Detail: res.Record.Error}
	}
	return doctor.Finding{Status: doctor.StatusOK, Summary: fmt.Sprintf("%s: ok on %s in %s", label, model, took)}
}

// selfJSON runs this binary and decodes its stdout; the exit code is ignored because a failed dispatch still reports.
func selfJSON(ctx context.Context, self string, into any, args ...string) error {
	res, runErr := proc.Run(ctx, proc.Spec{Name: self, Args: args})
	if err := json.Unmarshal(res.Stdout, into); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stderr)), "\n")
		return fmt.Errorf("%s %s printed no JSON: %s: %w", args[0], args[1], line, errors.Join(runErr, err))
	}
	return nil
}

const (
	// sampleBaseline is how many runs the cell's own runner gets: enough to know its longest run.
	sampleBaseline = 10
	// sampleQuiet is the longest silence a run may show; a longer one reads to the owner as an idle agent.
	sampleQuiet = 30 * time.Second
	// sampleRunTimeout ends one run; a run that needs it has already failed the comparison.
	sampleRunTimeout = "120s"
)

// runnerFields are the record fields that describe the runner itself, so they may differ between two runners.
var runnerFields = []string{"serve"}

// liveSample asks whether one cell behaves on the Pi runner as on its own runner (follow-up plan D6).
type liveSample struct {
	agent    route.AgentID
	provider route.ProviderID
	model    string
	runs     int
}

// sampleJob is one brief on one runner; even numbers read a file, odd ones edit one.
type sampleJob struct {
	runner route.Runner
	own    bool // a baseline run on the cell's own runner
	n      int
}

// sampleRun is one job's outcome: ok means the dispatch ended ok and the brief's result is right.
type sampleRun struct {
	job    sampleJob
	ok     bool
	why    string
	took   time.Duration
	quiet  time.Duration // longest silence between two events of the run
	fields []string      // the record's field names: its shape
}

// parseLiveSample reads "<agent>@<provider>/pi"; the sample compares that cell's own runner with Pi.
func parseLiveSample(cell, model string, runs int) (liveSample, error) {
	pair, runner, _ := strings.Cut(cell, "/")
	agent, provider, ok := strings.Cut(pair, "@")
	s := liveSample{agent: route.AgentID(agent), provider: route.ProviderID(provider), model: model, runs: runs}
	if !ok || runner != string(route.RunnerPi) || !s.agent.Valid() || provider == "" || runs < 1 {
		return s, fmt.Errorf("invalid --cell %q or --runs %d (want <agent>@<provider>/pi and at least 1 run)", cell, runs)
	}
	return s, nil
}

// liveSampleFlags registers --cell, --runs and --model; the returned func swaps the selected checks for the sample
// when --cell was given, with a time limit that fits its runs three at a time.
func liveSampleFlags(fs *flag.FlagSet) func([]doctor.Check, time.Duration) ([]doctor.Check, time.Duration, error) {
	cell := fs.String("cell", "", "with live: sample one cell, <agent>@<provider>/pi, on its own runner and on Pi")
	runs := fs.Int("runs", 50, "with --cell: Pi runs in the sample (the own runner gets up to 10)")
	model := fs.String("model", "", "with --cell: the model to sample (default: the route's own)")
	return func(selected []doctor.Check, limit time.Duration) ([]doctor.Check, time.Duration, error) {
		if *cell == "" {
			return selected, limit, nil
		}
		s, err := parseLiveSample(*cell, *model, *runs)
		if err != nil {
			return nil, 0, err
		}
		return []doctor.Check{doctor.NewCheck("live-sample", "live", s.check)},
			max(limit, time.Duration(s.runs+sampleBaseline)*20*time.Second), nil
	}
}

// check runs the briefs in a temp directory and reports each runner, then the comparison; it only reports.
func (s liveSample) check(ctx context.Context) []doctor.Finding {
	self, err := os.Executable()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "own binary path unknown", Detail: err.Error()}}
	}
	root, err := os.MkdirTemp("", "live-sample-")
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "no temp directory for the sample", Detail: err.Error()}}
	}
	defer func() { _ = os.RemoveAll(root) }()
	var own route.Runner // named, so the baseline stays on the vendor runner once pi is the cell's default
	if store, err := openVaultStore(ctx, ""); err == nil {
		tbl, _ := loadRoutingTable(store)
		_ = store.Close()
		own = ownRunner(tbl, s.agent, s.provider)
	}
	var jobs []sampleJob
	for n := range min(s.runs, sampleBaseline) {
		jobs = append(jobs, sampleJob{runner: own, own: true, n: n})
	}
	for n := range s.runs {
		jobs = append(jobs, sampleJob{runner: route.RunnerPi, n: n})
	}
	runs, _ := parallel.Map(ctx, liveWorkers, jobs, func(ctx context.Context, j sampleJob) (sampleRun, error) {
		return s.run(ctx, self, root, j), nil
	})
	base, pi := summarize(runs, true), summarize(runs, false)
	label := string(s.agent) + "@" + string(s.provider)
	return []doctor.Finding{base.finding(label + " own runner"), pi.finding(label + "/pi"), compareSample(label, base, pi)}
}

// run writes the fixture, dispatches one brief and checks what came back against it.
func (s liveSample) run(ctx context.Context, self, root string, j sampleJob) sampleRun {
	out := sampleRun{job: j}
	dir := filepath.Join(root, fmt.Sprintf("%s-%t-%d", cmp.Or(string(j.runner), "own"), j.own, j.n))
	token := fmt.Sprintf("alpha%dzulu", 7919*(j.n+3))
	if err := writeSampleFixture(dir, token); err != nil {
		out.why = err.Error()
		return out
	}
	brief := "Read facts.txt in the working directory and reply with the value of token only."
	if j.n%2 == 1 {
		brief = fmt.Sprintf("Append the line DONE-%d to notes.txt in the working directory, then reply with the single word ok.", j.n)
	}
	args := []string{"agents", "dispatch", "--agent", string(s.agent), "--provider", string(s.provider), "--fallback", "none",
		"--workdir", dir, "--timeout", sampleRunTimeout, "--format", "json"}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if j.runner != "" {
		args = append(args, "--runner", string(j.runner))
	}
	var res struct {
		Record     json.RawMessage `json:"record"`
		Completion struct {
			Answer string `json:"answer"`
		} `json:"completion"`
	}
	start := time.Now()
	if err := selfJSON(ctx, self, &res, append(args, "--", brief)...); err != nil {
		out.why = err.Error()
		return out
	}
	out.took = time.Since(start)
	var rec subagents.Dispatch
	var fields map[string]json.RawMessage
	if json.Unmarshal(res.Record, &rec) != nil || json.Unmarshal(res.Record, &fields) != nil {
		out.why = "the dispatch record is not readable"
		return out
	}
	out.fields = slices.Sorted(maps.Keys(fields))
	out.quiet = longestQuiet(filepath.Join(dispatchDir(), string(rec.ID)+".events.jsonl"), rec.Time, out.took)
	out.ok, out.why = sampleResult(rec, res.Completion.Answer, dir, token, j.n)
	return out
}

func writeSampleFixture(dir, token string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "facts.txt"), []byte("colour = green\ntoken = "+token+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("first line\n"), 0o644)
}

// sampleResult judges one run by what the brief asked for, not by the status alone.
func sampleResult(rec subagents.Dispatch, answer, dir, token string, n int) (bool, string) {
	if rec.Status != status.DispatchOK {
		return false, fmt.Sprintf("run %d ended %s: %s", n, rec.Status, rec.Error)
	}
	if n%2 == 0 {
		if !strings.Contains(answer, token) {
			return false, fmt.Sprintf("run %d did not answer with the token", n)
		}
		return true, ""
	}
	notes, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
	if err != nil || !strings.Contains(string(notes), fmt.Sprintf("DONE-%d", n)) || !strings.Contains(string(notes), "first line") {
		return false, fmt.Sprintf("run %d did not append its line to notes.txt", n)
	}
	return true, ""
}

// longestQuiet is the longest gap between two events of a run, counting its start and its end.
func longestQuiet(events string, start time.Time, took time.Duration) time.Duration {
	f, err := os.Open(events)
	if err != nil {
		return took // no event log: the whole run was silent as far as a watcher can tell
	}
	defer func() { _ = f.Close() }()
	last, longest := start, time.Duration(0)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var ev struct {
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Timestamp.IsZero() {
			continue
		}
		longest, last = max(longest, ev.Timestamp.Sub(last)), ev.Timestamp
	}
	if sc.Err() != nil {
		return took // unreadable event log: treat like a missing one
	}
	return max(longest, start.Add(took).Sub(last))
}

// sampleSummary is one runner's runs taken together.
type sampleSummary struct {
	runs, ok       int
	longest, quiet time.Duration
	why            string
	fields         []string // fields every ok run's record carries
}

func summarize(runs []sampleRun, own bool) sampleSummary {
	var s sampleSummary
	for _, r := range runs {
		if r.job.own != own {
			continue
		}
		s.runs++
		s.longest, s.quiet = max(s.longest, r.took), max(s.quiet, r.quiet)
		if !r.ok {
			s.why = cmp.Or(s.why, r.why)
			continue
		}
		if s.ok++; s.ok == 1 {
			s.fields = r.fields
			continue
		}
		s.fields = slices.DeleteFunc(slices.Clone(s.fields), func(f string) bool { return !slices.Contains(r.fields, f) })
	}
	return s
}

func (s sampleSummary) finding(label string) doctor.Finding {
	f := doctor.Finding{Status: doctor.StatusOK, Detail: s.why, Summary: fmt.Sprintf("%s: %d of %d runs right, longest %s, longest silence %s",
		label, s.ok, s.runs, s.longest.Round(100*time.Millisecond), s.quiet.Round(100*time.Millisecond))}
	if s.ok != s.runs {
		f.Status = doctor.StatusWarn
	}
	return f
}

// compareSample applies the owner's criteria: every Pi run right, none slower than twice the own runner's longest,
// none silent past sampleQuiet, and the same record shape.
func compareSample(label string, own, pi sampleSummary) doctor.Finding {
	var misses []string
	if pi.ok != pi.runs || pi.runs == 0 {
		misses = append(misses, fmt.Sprintf("%d of %d Pi runs right", pi.ok, pi.runs))
	}
	if own.ok == 0 {
		misses = append(misses, "the own runner gave no right run to compare with")
	} else if pi.longest > 2*own.longest {
		misses = append(misses, fmt.Sprintf("longest Pi run %s is over twice the own runner's %s",
			pi.longest.Round(100*time.Millisecond), own.longest.Round(100*time.Millisecond)))
	}
	if pi.quiet > sampleQuiet {
		misses = append(misses, fmt.Sprintf("a Pi run was silent for %s", pi.quiet.Round(time.Second)))
	}
	differ := func(a, b []string) []string {
		return slices.DeleteFunc(slices.Clone(a), func(f string) bool { return slices.Contains(b, f) || slices.Contains(runnerFields, f) })
	}
	if d := append(differ(own.fields, pi.fields), differ(pi.fields, own.fields)...); len(d) > 0 && own.ok > 0 && pi.ok > 0 {
		misses = append(misses, "record fields differ: "+strings.Join(d, ", "))
	}
	if len(misses) > 0 {
		return doctor.Finding{Status: doctor.StatusWarn, Summary: label + "/pi: not verified as a default runner", Detail: strings.Join(misses, "; ")}
	}
	return doctor.Finding{Status: doctor.StatusOK, Summary: fmt.Sprintf("%s/pi: verified on %d runs (every run right, none over twice the own runner, no silence over %s, same record shape)",
		label, pi.runs, sampleQuiet)}
}
