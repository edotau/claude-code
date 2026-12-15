package doctor

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

const liveRules = "Read-only task: do not create, edit or delete any file. Answer in at most 4 lines with file:line evidence. "

var liveTasks = []string{
	"Find one query against state/memory/memory.db that no index serves, and name the index that would.",
	"Find one test file whose name breaks docs/reference/testing.md test file naming, or say none.",
	"Find one test that no longer exercises the code it names (stale), or say none, and why.",
	"Propose one missing test case for a recently changed function: its input and the expected result.",
	"Name one function over 40 lines and how to split it into two cohesive helpers.",
	"Find one place that reads a file on every call where a cache would serve, and how to cache it.",
}

const (
	// LiveWorkers keeps the fan-out under the rate limit a workspace applies to parallel small requests.
	LiveWorkers = 3
	// LiveTimeout is the per-check limit doctor uses for the live matrix when --timeout is not given.
	LiveTimeout = 20 * time.Minute
)

// loginTask is the short prompt a sign-in check sends, where only the route matters.
const loginTask = "Reply with the single word ok."

// LiveTask is cell i's read-only question; cycling by index asks every question once a run has six cells.
func LiveTask(i int) string {
	return liveRules + liveTasks[i%len(liveTasks)]
}

var LiveAgents = []route.AgentID{
	route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
}

// LiveCell is one pair to prove; runner is empty for the route's own runner, named by own where a default replaces it.
type LiveCell struct {
	Agent    route.AgentID
	Provider route.ProviderID
	Runner   route.Runner
	Own      route.Runner
	Task     string
}

// OwnRunner is the agent's pinned runner where a runner default would replace it; "" leaves the choice to the planner.
func OwnRunner(tbl *table.Table, agent route.AgentID, provider route.ProviderID) route.Runner {
	replaced := slices.ContainsFunc(tbl.RunnerDefaults(), func(d table.RunnerDefault) bool {
		return d.Agent == agent && (d.Provider == provider ||
			(provider == route.ProviderAIGateway && d.Provider == route.ProviderDatabricks))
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

// LiveFinding runs the task on one cell; a pair the planner has no route for is a skip, not a fault.
func LiveFinding(ctx context.Context, self string, c LiveCell) Finding {
	label := string(c.Agent) + "@" + string(c.Provider)
	args := []string{"agents", "dispatch", "--agent", string(c.Agent), "--provider", string(c.Provider)}
	if c.Runner != "" {
		label += "/" + string(c.Runner)
	}
	if runner := cmp.Or(c.Runner, c.Own); runner != "" {
		args = append(args, "--runner", string(runner))
	}
	var res struct {
		Record subagents.Dispatch `json:"record"`
	}
	task, timeout := loginTask, "90s"
	if c.Task != "" {
		task, timeout = c.Task, "180s"
		args = append(args, "--read-only")
	}
	start := time.Now()
	err := SelfJSON(ctx, self, &res, append(args, "--timeout", timeout, "--format", "json", "--", task)...)
	took := time.Since(start).Round(100 * time.Millisecond)
	model := res.Record.Route.DisplayModel()
	switch {
	case err != nil && strings.Contains(err.Error(), "no route"):
		return Finding{Status: StatusSkip, Summary: label + ": no route"}
	case err != nil:
		return Finding{Status: StatusWarn, Summary: label + ": dispatch gave no record", Detail: err.Error()}
	case res.Record.Status != status.DispatchOK:
		summary := fmt.Sprintf("%s: %s on %s", label, res.Record.Status, model)
		return Finding{Status: StatusWarn, Summary: summary, Detail: res.Record.Error}
	}
	answer, _, _ := strings.Cut(strings.TrimSpace(res.Record.Answer), "\n")
	return Finding{Status: StatusOK, Summary: fmt.Sprintf("%s: ok on %s in %s", label, model, took), Detail: answer}
}

// SelfJSON runs this binary and decodes its stdout; the exit code is ignored because a failed dispatch still reports.
func SelfJSON(ctx context.Context, self string, into any, args ...string) error {
	res, runErr := proc.Run(ctx, proc.Spec{Name: self, Args: args})
	if err := json.Unmarshal(res.Stdout, into); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stderr)), "\n")
		return fmt.Errorf("%s %s printed no JSON: %s: %w", args[0], args[1], line, errors.Join(runErr, err))
	}
	return nil
}

const (
	// SampleBaseline is how many runs the cell's own runner gets: enough to know its longest run.
	SampleBaseline = 10
	// sampleQuiet is the longest silence a run may show; a longer one reads to the owner as an idle agent.
	sampleQuiet = 30 * time.Second
	// SampleRunTimeout ends one run; a run that needs it has already failed the comparison.
	SampleRunTimeout = "120s"
)

// runnerFields are the record fields that describe the runner itself, so they may differ between two runners.
var runnerFields = []string{"serve"}

// SampleJob is one brief on one runner; even numbers read a file, odd ones edit one.
type SampleJob struct {
	Runner route.Runner
	Own    bool // a baseline run on the cell's own runner
	N      int
}

// SampleRun is one job's outcome: ok means the dispatch ended ok and the brief's result is right.
type SampleRun struct {
	Job    SampleJob
	Ok     bool
	Why    string
	Took   time.Duration
	Quiet  time.Duration // longest silence between two events of the run
	Fields []string      // the record's field names: its shape
}

func WriteSampleFixture(dir, token string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "facts.txt"), []byte("colour = green\ntoken = "+token+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("first line\n"), 0o644)
}

// SampleResult judges one run by what the brief asked for, not by the status alone.
func SampleResult(rec subagents.Dispatch, answer, dir, token string, n int) (bool, string) {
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

// LongestQuiet is the longest gap between two events of a run, counting its start and its end.
func LongestQuiet(events string, start time.Time, took time.Duration) time.Duration {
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

func (s sampleSummary) Finding(label string) Finding {
	f := Finding{Status: StatusOK, Detail: s.why, Summary: fmt.Sprintf("%s: %d of %d runs right, longest %s, longest silence %s",
		label, s.ok, s.runs, s.longest.Round(100*time.Millisecond), s.quiet.Round(100*time.Millisecond))}
	if s.ok != s.runs {
		f.Status = StatusWarn
	}
	return f
}

func Summarize(runs []SampleRun, own bool) sampleSummary {
	var s sampleSummary
	for _, r := range runs {
		if r.Job.Own != own {
			continue
		}
		s.runs++
		s.longest, s.quiet = max(s.longest, r.Took), max(s.quiet, r.Quiet)
		if !r.Ok {
			s.why = cmp.Or(s.why, r.Why)
			continue
		}
		if s.ok++; s.ok == 1 {
			s.fields = r.Fields
			continue
		}
		s.fields = slices.DeleteFunc(slices.Clone(s.fields), func(f string) bool { return !slices.Contains(r.Fields, f) })
	}
	return s
}

// CompareSample applies the owner's criteria: every Pi run right, none slower than twice the own runner's longest,
// none silent past sampleQuiet, and the same record shape.
func CompareSample(label string, own, pi sampleSummary) Finding {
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
		return Finding{Status: StatusWarn, Summary: label + "/pi: not verified as a default runner", Detail: strings.Join(misses, "; ")}
	}
	return Finding{Status: StatusOK, Summary: fmt.Sprintf("%s/pi: verified on %d runs (every run right, none over twice the own runner, no silence over %s, same record shape)",
		label, pi.runs, sampleQuiet)}
}

// ScanJSONL visits each non-empty line; visit returns false for a malformed line, which is counted, not fatal.
func ScanJSONL(path string, visit func([]byte) bool) (malformed int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !visit([]byte(line)) {
			malformed++
		}
	}
	return malformed, sc.Err()
}
