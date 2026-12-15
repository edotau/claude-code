package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

// checkLive dispatches one tiny task through every agent and provider pair that resolves to a route.
func checkLive(ctx context.Context) []doctor.Finding {
	self, err := os.Executable()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "own binary path unknown", Detail: err.Error()}}
	}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "vault unreadable", Detail: err.Error()}}
	}
	reg, err := gateway.LoadProviderRegistry(store)
	tbl, _ := gateway.LoadRoutingTable(store) // nil without a table: every cell then keeps the planner's runner
	_ = store.Close()                         // the registry is a copy; a close error cannot change the cells
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "provider registry unreadable", Detail: err.Error()}}
	}
	var cells []doctor.LiveCell
	for _, agent := range doctor.LiveAgents {
		for _, provider := range reg.AllProviders() {
			if provider.Disabled || provider.ID == route.ProviderAIGateway {
				continue
			}
			cells = append(cells, doctor.LiveCell{Agent: agent, Provider: provider.ID, Own: doctor.OwnRunner(tbl, agent, provider.ID)})
			// The Pi runner is the other way a pooled workspace provider is reached, and it breaks apart from vendor CLIs.
			if provider.ID.IsDatabricksWorkspace() {
				cells = append(cells, doctor.LiveCell{Agent: agent, Provider: provider.ID, Runner: route.RunnerPi})
			}
		}
	}
	for i := range cells {
		cells[i].Task = doctor.LiveTask(i)
	}
	out, _ := parallel.Map(ctx, doctor.LiveWorkers, cells, func(ctx context.Context, c doctor.LiveCell) (doctor.Finding, error) {
		return doctor.LiveFinding(ctx, self, c), nil
	})
	return out
}

// liveSample asks whether one cell behaves on the Pi runner as on its own runner (follow-up plan D6).
type liveSample struct {
	agent    route.AgentID
	provider route.ProviderID
	model    string
	runs     int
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
			max(limit, time.Duration(s.runs+doctor.SampleBaseline)*20*time.Second), nil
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
	if store, err := gateway.OpenVaultStore(ctx, ""); err == nil {
		tbl, _ := gateway.LoadRoutingTable(store)
		_ = store.Close()
		own = doctor.OwnRunner(tbl, s.agent, s.provider)
	}
	var jobs []doctor.SampleJob
	for n := range min(s.runs, doctor.SampleBaseline) {
		jobs = append(jobs, doctor.SampleJob{Runner: own, Own: true, N: n})
	}
	for n := range s.runs {
		jobs = append(jobs, doctor.SampleJob{Runner: route.RunnerPi, N: n})
	}
	runs, _ := parallel.Map(ctx, doctor.LiveWorkers, jobs, func(ctx context.Context, j doctor.SampleJob) (doctor.SampleRun, error) {
		return s.run(ctx, self, root, j), nil
	})
	base, pi := doctor.Summarize(runs, true), doctor.Summarize(runs, false)
	label := string(s.agent) + "@" + string(s.provider)
	return []doctor.Finding{base.Finding(label + " own runner"), pi.Finding(label + "/pi"), doctor.CompareSample(label, base, pi)}
}

// run writes the fixture, dispatches one brief and checks what came back against it.
func (s liveSample) run(ctx context.Context, self, root string, j doctor.SampleJob) doctor.SampleRun {
	out := doctor.SampleRun{Job: j}
	dir := filepath.Join(root, fmt.Sprintf("%s-%t-%d", cmp.Or(string(j.Runner), "own"), j.Own, j.N))
	token := fmt.Sprintf("alpha%dzulu", 7919*(j.N+3))
	if err := doctor.WriteSampleFixture(dir, token); err != nil {
		out.Why = err.Error()
		return out
	}
	brief := "Read facts.txt in the working directory and reply with the value of token only."
	if j.N%2 == 1 {
		brief = fmt.Sprintf("Append the line DONE-%d to notes.txt in the working directory, then reply with the single word ok.", j.N)
	}
	args := []string{"agents", "dispatch", "--agent", string(s.agent), "--provider", string(s.provider), "--fallback", "none",
		"--workdir", dir, "--timeout", doctor.SampleRunTimeout, "--format", "json"}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if j.Runner != "" {
		args = append(args, "--runner", string(j.Runner))
	}
	var res struct {
		Record     json.RawMessage `json:"record"`
		Completion struct {
			Answer string `json:"answer"`
		} `json:"completion"`
	}
	start := time.Now()
	if err := doctor.SelfJSON(ctx, self, &res, append(args, "--", brief)...); err != nil {
		out.Why = err.Error()
		return out
	}
	out.Took = time.Since(start)
	var rec subagents.Dispatch
	var fields map[string]json.RawMessage
	if json.Unmarshal(res.Record, &rec) != nil || json.Unmarshal(res.Record, &fields) != nil {
		out.Why = "the dispatch record is not readable"
		return out
	}
	out.Fields = slices.Sorted(maps.Keys(fields))
	out.Quiet = doctor.LongestQuiet(filepath.Join(agents.DispatchDir(), string(rec.ID)+".events.jsonl"), rec.Time, out.Took)
	out.Ok, out.Why = doctor.SampleResult(rec, res.Completion.Answer, dir, token, j.N)
	return out
}

// checkDaemon reports the recorded proxy daemon: its process and its /healthz answer.
func checkDaemon(ctx context.Context) []doctor.Finding {
	life := &daemon.Lifecycle{StateDir: paths.StateDir()}
	st, err := life.Status(ctx)
	f := doctor.Finding{Status: doctor.StatusOK, Summary: strings.TrimPrefix(gateway.FormatProxyStatus(st), "proxy: ")}
	switch {
	case err != nil:
		f = doctor.Finding{Status: doctor.StatusFail, Summary: "proxy state unreadable", Detail: err.Error()}
	case !st.Healthy:
		f.Status, f.FixCommand = doctor.StatusWarn, "claude-code gateway proxy --restart"
	}
	return []doctor.Finding{f}
}
